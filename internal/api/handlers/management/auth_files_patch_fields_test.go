package management

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	sdkauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/gin-gonic/gin"
)

func TestRegisterAuthFromFileParsesCredentialOptions(t *testing.T) {
	for _, tc := range []struct {
		name, payload, want string
		get                 func(*coreauth.Auth) string
	}{
		{
			name:    "websockets",
			payload: `{"type":"codex","email":"user@example.com","websockets":true}`,
			want:    "true",
			get:     func(auth *coreauth.Auth) string { return auth.Attributes["websockets"] },
		},
		{
			name:    "HTTP to WebSocket alias",
			payload: `{"type":"codex","auth_kind":"oauth2","http-to-websockets":"true"}`,
			want:    "true",
			get:     func(auth *coreauth.Auth) string { return auth.Attributes["http_to_websockets"] },
		},
		{
			name:    "file API key ignores HTTP to WebSocket",
			payload: `{"type":"codex","auth_kind":"api-key","http_to_websockets":true}`,
			get:     func(auth *coreauth.Auth) string { return auth.Attributes["http_to_websockets"] },
		},
		{
			name:    "file API key with legacy email",
			payload: `{"type":"codex","email":"user@example.com","auth_kind":"api-key"}`,
			want:    coreauth.AuthKindAPIKey,
			get:     func(auth *coreauth.Auth) string { return auth.Attributes[coreauth.AttributeAuthKind] },
		},
		{
			name:    "private proxy URL",
			payload: `{"type":"codex","email":"user@example.com","proxy_url":"http://127.0.0.1:8080"}`,
			want:    "http://127.0.0.1:8080",
			get:     func(auth *coreauth.Auth) string { return auth.ProxyURL },
		},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				authDir := t.TempDir()
				manager := coreauth.NewManager(nil, nil, nil)
				h := &Handler{cfg: &config.Config{AuthDir: authDir}, authManager: manager}
				path := filepath.Join(authDir, "codex.json")
				data := []byte(tc.payload)
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatalf("write auth file: %v", err)
				}
				if err := h.registerAuthFromFile(t.Context(), authDir, path, data); err != nil {
					t.Fatalf("register auth file: %v", err)
				}
				registered, ok := manager.GetByID("codex.json")
				if !ok || registered == nil {
					t.Fatal("registered auth not found")
				}
				if got := tc.get(registered); got != tc.want {
					t.Fatalf("%s = %q, want %q", tc.name, got, tc.want)
				}
			},
		)
	}
}

func TestListAuthFilesIncludesWebsockets(t *testing.T) {
	authDir := t.TempDir()
	path := filepath.Join(authDir, "codex.json")
	if err := os.WriteFile(path, []byte(`{"type":"codex","websockets":true}`), 0o600); err != nil {
		t.Fatalf("write auth file: %v", err)
	}
	manager := coreauth.NewManager(nil, nil, nil)
	auth := &coreauth.Auth{
		ID:       "auth-1",
		Provider: "codex",
		FileName: "codex.json",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			"path":       path,
			"websockets": "true",
		},
		Metadata: map[string]any{"websockets": true, "priority": float64(7), "note": "shared account"},
	}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("register auth: %v", err)
	}

	h := &Handler{cfg: &config.Config{AuthDir: authDir}, authManager: manager}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet, "/auth-files", nil)

	h.ListAuthFiles(c)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	var payload struct {
		Files []map[string]any `json:"files"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if len(payload.Files) != 1 {
		t.Fatalf("files length = %d, want 1", len(payload.Files))
	}
	if payload.Files[0]["websockets"] != true {
		t.Fatalf("websockets = %#v, want true", payload.Files[0]["websockets"])
	}
	if payload.Files[0]["priority"] != float64(7) {
		t.Fatalf("priority = %#v, want 7", payload.Files[0]["priority"])
	}
	if payload.Files[0]["note"] != "shared account" {
		t.Fatalf("note = %#v, want shared account", payload.Files[0]["note"])
	}
}

func TestRemoveAuthDeletesAllAuthsFromSameFile(t *testing.T) {
	authDir := t.TempDir()
	path := filepath.Join(authDir, "codex.json")
	manager := coreauth.NewManager(nil, nil, nil)
	otherPath := filepath.Join(t.TempDir(), "codex.json")
	entries := []*coreauth.Auth{
		{ID: "codex.json", Provider: "codex", FileName: "codex.json"},
		{ID: "derived-path", Provider: "codex", Attributes: map[string]string{"path": path}},
		{ID: "derived-source", Provider: "codex", Attributes: map[string]string{"source": path}},
		{ID: "derived-file", Provider: "codex", FileName: "codex.json", Attributes: map[string]string{"path": path}},
		{
			ID: "different-source", Provider: "codex", FileName: "codex.json",
			Attributes: map[string]string{"path": otherPath},
		},
	}
	for _, entry := range entries {
		if _, err := manager.Register(context.Background(), entry); err != nil {
			t.Fatalf("register auth %s: %v", entry.ID, err)
		}
	}

	h := &Handler{cfg: &config.Config{AuthDir: authDir}, authManager: manager}
	if errRemove := h.removeAuth(context.Background(), authDir, path); errRemove != nil {
		t.Fatalf("remove auth: %v", errRemove)
	}

	for _, id := range []string{"codex.json", "derived-path", "derived-source", "derived-file"} {
		if _, ok := manager.GetByID(id); ok {
			t.Fatalf("expected auth %s to be removed", id)
		}
	}
	if _, ok := manager.GetByID("different-source"); !ok {
		t.Fatal("expected auth with same filename from another source to remain")
	}
}

func TestRemoveAuthDeletesFallbackAuthIDForPath(t *testing.T) {
	authDir := t.TempDir()
	manager := coreauth.NewManager(nil, nil, nil)
	if _, err := manager.Register(
		context.Background(), &coreauth.Auth{ID: "nested/codex.json", Provider: "codex"},
	); err != nil {
		t.Fatalf("register auth: %v", err)
	}
	h := &Handler{cfg: &config.Config{AuthDir: authDir}, authManager: manager}
	if errRemove := h.removeAuth(
		context.Background(), authDir, filepath.Join(authDir, "nested", "codex.json"),
	); errRemove != nil {
		t.Fatalf("remove auth: %v", errRemove)
	}
	if _, ok := manager.GetByID("nested/codex.json"); ok {
		t.Fatal("expected fallback auth ID to be removed")
	}
}

type authPatchRefreshStore struct {
	coreauth.Store
	beforeRefreshSave func()
}

func (s authPatchRefreshStore) Save(ctx context.Context, auth *coreauth.Auth) (string, error) {
	if !auth.LastRefreshedAt.IsZero() {
		s.beforeRefreshSave()
	}
	return s.Store.Save(ctx, auth)
}

func TestAuthFilePatchesRejectSnapshotBeforeRenewal(t *testing.T) {
	const base = "/v0/management/auth-files"
	const name = "synthetic-renewal.json"
	const refreshedAccess, refreshedGrant = "rotated-access-" + name, "rotated-refresh-" + name
	for _, endpoint := range []string{"fields", "status"} {
		t.Run(
			endpoint, func(t *testing.T) {
				dir := t.TempDir()
				files := sdkauth.NewFileTokenStore()
				files.SetBaseDir(dir)
				saving, release := make(chan struct{}), make(chan struct{})
				allowSave := sync.OnceFunc(func() { close(release) })
				var requests sync.WaitGroup
				defer requests.Wait()
				defer allowSave()
				store := authPatchRefreshStore{
					Store: files, beforeRefreshSave: sync.OnceFunc(
						func() {
							close(saving)
							<-release
						},
					),
				}
				manager := coreauth.NewManager(store, nil, nil)
				manager.SetHomeClientProvider(func() coreauth.HomeClient { return nil })
				executor := &originalBatchRefreshExecutor{}
				manager.RegisterExecutor(executor)
				cooldowns := coreauth.NewFileCooldownStateStore(t.TempDir())
				manager.SetCooldownStateStore(cooldowns)
				initial, err := manager.Register(
					t.Context(), &coreauth.Auth{
						ID: name, FileName: name, Provider: executor.Identifier(), Status: coreauth.StatusActive,
						Metadata: map[string]any{
							"type": executor.Identifier(), "note": "original",
							"access_token": "fixture-access", "refresh_token": "fixture-refresh",
						},
					},
				)
				if err != nil {
					t.Fatal(err)
				}
				manager.MarkResult(
					t.Context(), coreauth.Result{
						AuthID: name, AuthGeneration: initial.Generation, Provider: initial.Provider,
						Model: "fixture-model",
						Error: &coreauth.Error{
							HTTPStatus: http.StatusTooManyRequests, Message: "fixture quota cooldown",
						},
					},
				)
				h := &Handler{cfg: &config.Config{AuthDir: dir}, authManager: manager, tokenStore: files}
				var hooked *coreauth.Auth
				h.SetPostAuthPersistHook(
					func(_ context.Context, auth *coreauth.Auth) error {
						hooked = auth
						return nil
					},
				)
				router := resourceMutationEngine(t, h)
				router.GET(base, h.ListAuthFiles)
				router.POST(base+"/refresh", h.RefreshAuthFile)
				router.PATCH(base+"/fields", h.PatchAuthFileFields)
				router.PATCH(base+"/status", h.PatchAuthFileStatus)
				request := func(ctx context.Context, method, path, body string) *httptest.ResponseRecorder {
					req := httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body))
					req.RemoteAddr = "127.0.0.1:12345"
					req.Header.Set("Content-Type", "application/json")
					response := httptest.NewRecorder()
					router.ServeHTTP(response, req)
					return response
				}
				wait := func(entered <-chan struct{}, stage string) {
					t.Helper()
					select {
					case <-entered:
					case <-time.After(3 * time.Second):
						t.Fatalf("did not reach %s", stage)
					}
				}
				identity := fmt.Sprintf(`{"name":%q,"auth_index":%q}`, name, initial.Index)
				var renewed *httptest.ResponseRecorder
				requests.Go(func() { renewed = request(t.Context(), http.MethodPost, base+"/refresh", identity) })
				wait(saving, "renewal persistence")

				body := fmt.Sprintf(`{"name":%q,"auth-index":%q,"note":"edited"}`, name, initial.Index)
				if endpoint == "status" {
					body = fmt.Sprintf(`{"name":%q,"auth_index":%q,"disabled":true}`, name, initial.Index)
				}
				patchPath := base + "/" + endpoint
				queued := &inspectionQueueContext{Context: t.Context(), entered: make(chan struct{})}
				var stale *httptest.ResponseRecorder
				requests.Go(func() { stale = request(queued, http.MethodPatch, patchPath, body) })
				// The PATCH has selected its snapshot when it starts waiting for the manager mutation.
				wait(queued.entered, "PATCH mutation queue")
				allowSave()
				requests.Wait()

				var receipt coreauth.ForceRefreshResult
				if renewed.Code != http.StatusOK || json.Unmarshal(renewed.Body.Bytes(), &receipt) != nil ||
					receipt.RefreshedAt.IsZero() {
					t.Fatalf("renewal status=%d body=%s", renewed.Code, renewed.Body)
				}
				result := decodeMutationHeader(t, stale)
				if stale.Code != http.StatusConflict || result.Outcome != "rejected" ||
					result.ConfirmedEffect ||
					hooked != nil {
					t.Fatalf(
						"stale PATCH status=%d body=%s outcome=%s confirmed=%t hook=%t",
						stale.Code, stale.Body, result.Outcome, result.ConfirmedEffect, hooked != nil,
					)
				}
				readBack := func(note string, disabled, cooled bool) {
					t.Helper()
					disk := readLocalCodexFixture(t, filepath.Join(dir, name))
					current, found := manager.GetByID(name)
					if !found || current.Disabled != disabled || current.Metadata["note"] != note ||
						disk["disabled"] != disabled || disk["note"] != note {
						t.Fatal("disk and manager did not retain the expected note and disabled flag")
					}
					for key, want := range map[string]string{
						"access_token": refreshedAccess, "refresh_token": refreshedGrant,
					} {
						if disk[key] != want || current.Metadata[key] != want {
							t.Fatalf("disk or manager lost the renewed %s", key)
						}
					}
					listed := request(t.Context(), http.MethodGet, base+"?auth_index="+initial.Index, "")
					var result struct {
						Files []struct {
							Name        string                  `json:"name"`
							Index       string                  `json:"auth_index"`
							Note        string                  `json:"note"`
							Disabled    bool                    `json:"disabled"`
							LastRefresh time.Time               `json:"last_refresh"`
							Cooldowns   []coreauth.CooldownView `json:"cooldowns"`
						}
					}
					if listed.Code != http.StatusOK || json.Unmarshal(listed.Body.Bytes(), &result) != nil ||
						len(result.Files) != 1 {
						t.Fatalf("list status=%d, want one credential by index", listed.Code)
					}
					entry := result.Files[0]
					if entry.Name != name || entry.Index != initial.Index || entry.Note != note ||
						entry.Disabled != disabled ||
						!entry.LastRefresh.Equal(receipt.RefreshedAt) ||
						(len(entry.Cooldowns) > 0) != cooled {
						t.Fatalf("list returned the wrong credential state: %+v", entry)
					}
					if strings.Contains(listed.Body.String(), "rotated-") {
						t.Fatal("list exposed renewed token data")
					}
					if records, err := cooldowns.Load(t.Context()); err != nil || (len(records) > 0) != cooled {
						t.Fatalf("persisted cooldown present=%t, want %t: %v", len(records) > 0, cooled, err)
					}
				}
				readBack("original", false, true)
				callResourceMutation(
					t, router, http.MethodPatch, patchPath, body, http.StatusOK, "succeeded", "credential.published",
				)
				if hooked == nil || hooked.Disabled != (endpoint == "status") ||
					hooked.Metadata["refresh_token"] != refreshedGrant {
					t.Fatal("persist hook did not receive the committed update")
				}
				if endpoint == "status" {
					readBack("original", true, false)
				} else {
					readBack("edited", false, true)
				}
				t.Log("renewal 200, stale PATCH 409, retry 200; disk and indexed list agree")
			},
		)
	}
}

func TestPatchAuthFileFieldsUpdatesWebsockets(t *testing.T) {
	store := &memoryAuthStore{}
	manager := coreauth.NewManager(store, nil, nil)
	auth := &coreauth.Auth{
		ID:       "auth-1",
		Provider: "codex",
		FileName: "codex.json",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{"websockets": false},
	}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("register auth: %v", err)
	}

	h := &Handler{authManager: manager}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(
		http.MethodPatch,
		"/auth-files/fields",
		bytes.NewBufferString(`{"name":"auth-1","websockets":true}`),
	)
	c.Request.Header.Set("Content-Type", "application/json")

	h.PatchAuthFileFields(c)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	updated, ok := manager.GetByID("auth-1")
	if !ok {
		t.Fatal("updated auth not found")
	}
	if updated.Metadata["websockets"] != true {
		t.Fatalf("metadata websockets = %#v, want true", updated.Metadata["websockets"])
	}
	if updated.Attributes["websockets"] != "true" {
		t.Fatalf("attribute websockets = %q, want true", updated.Attributes["websockets"])
	}
	store.mu.Lock()
	persisted := store.items["auth-1"]
	store.mu.Unlock()
	if persisted == nil || persisted.Metadata["websockets"] != true {
		t.Fatalf("persisted websockets = %#v", persisted)
	}
}

func TestPatchAuthFileFieldsCodexHTTPToWebsockets(t *testing.T) {
	dir := t.TempDir()
	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(dir)
	manager := coreauth.NewManager(store, nil, nil)
	h := &Handler{cfg: &config.Config{AuthDir: dir}, authManager: manager, tokenStore: store}
	path := filepath.Join(dir, "codex.json")
	source := []byte(`{"type":"codex","auth_kind":"oauth","websockets":false}`)
	if err := h.saveUploadedAuth(t.Context(), dir, path, source); err != nil {
		t.Fatal(err)
	}
	for _, patch := range []struct {
		body string
		want bool
	}{
		{`{"name":"codex.json","http-to-websockets":true}`, true},
		{`{"name":"codex.json","http_to_websockets":false,"http-to-websockets":true}`, false},
	} {
		response := runConfigListRequest(h.PatchAuthFileFields, http.MethodPatch, "/auth-files/fields", patch.body)
		if response.Code != http.StatusOK {
			t.Fatalf("patch failed: %d %s", response.Code, response.Body.String())
		}
		current, _ := manager.GetByID("codex.json")
		loaded, _, err := authFromFile(dir, path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, credential := range []*coreauth.Auth{current, loaded} {
			entry := h.buildAuthFileEntry(credential)
			if entry["http_to_websockets"] != patch.want || entry["websockets"] != false ||
				credential.Metadata["http-to-websockets"] != nil {
				t.Fatal("transport preference changed the downstream WebSocket setting or failed to persist")
			}
		}
	}
}

func TestAuthFileTransportDiskAndUpload(t *testing.T) {
	for _, tc := range []struct {
		provider, kind string
		allow          bool
	}{
		{"codex", "oauth2", true}, {"codex", "api_key", false}, {"xai", "oauth", false},
	} {
		dir := t.TempDir()
		store := sdkauth.NewFileTokenStore()
		store.SetBaseDir(dir)
		manager := coreauth.NewManager(store, nil, nil)
		h := &Handler{cfg: &config.Config{AuthDir: dir}, authManager: manager, tokenStore: store}
		source := fmt.Sprintf(
			`{"type":%q,"auth_kind":%q,"http-to-websockets":true,"using-api":"false"}`,
			tc.provider, tc.kind,
		)
		if err := h.saveUploadedAuth(t.Context(), dir, filepath.Join(dir, "test.json"), []byte(source)); err != nil {
			t.Fatal(err)
		}
		for _, handler := range []*Handler{h, {cfg: h.cfg}} {
			response := runConfigListRequest(handler.ListAuthFiles, http.MethodGet, "/auth-files", "")
			var result struct {
				Files []map[string]any `json:"files"`
			}
			if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || len(result.Files) != 1 {
				t.Fatalf("list status=%d error=%v", response.Code, err)
			}
			file := result.Files[0]
			enabled, present := file["http_to_websockets"]
			if file["using_api"] != false || present != tc.allow || present && enabled != true {
				t.Fatalf("wrong transport options: provider=%s kind=%s", tc.provider, tc.kind)
			}
		}
		if !tc.allow {
			resp := runConfigListRequest(
				h.PatchAuthFileFields, http.MethodPatch, "/auth-files/fields",
				`{"name":"test.json","http_to_websockets":true}`,
			)
			if resp.Code != http.StatusBadRequest {
				t.Fatalf("patch accepted %s %s: %d", tc.provider, tc.kind, resp.Code)
			}
		}
	}
}

func TestPatchAuthFileFieldsPreservesFilePrioritySource(t *testing.T) {
	store := &memoryAuthStore{}
	manager := coreauth.NewManager(store, nil, nil)
	auth := &coreauth.Auth{
		ID:       "plugin.json",
		FileName: "plugin.json",
		Provider: "plugin",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{"type": "plugin"},
		Attributes: map[string]string{
			coreauth.AttributeSourceBackend: coreauth.AuthSourceFile,
		},
	}
	if _, err := manager.Register(t.Context(), auth); err != nil {
		t.Fatal(err)
	}
	h := &Handler{authManager: manager}
	for _, tc := range []struct {
		priority      int
		wantInherited bool
	}{
		{priority: 7, wantInherited: true},
		{priority: 0, wantInherited: false},
	} {
		recorder := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(recorder)
		c.Request = httptest.NewRequest(
			http.MethodPatch, "/auth-files/fields", bytes.NewBufferString(
				fmt.Sprintf(`{"name":"plugin.json","priority":%d}`, tc.priority),
			),
		)
		c.Request.Header.Set("Content-Type", "application/json")
		h.PatchAuthFileFields(c)
		if recorder.Code != http.StatusOK {
			t.Fatalf("priority=%d: status=%d body=%s", tc.priority, recorder.Code, recorder.Body.String())
		}
		updated, ok := manager.GetByID(auth.ID)
		if !ok || updated == nil || (updated.Attributes[coreauth.AttributeFilePriority] == "true") != tc.wantInherited {
			t.Fatalf("priority=%d: published auth=%#v", tc.priority, updated)
		}
		store.mu.Lock()
		persisted := store.items[auth.ID]
		store.mu.Unlock()
		if persisted == nil || (persisted.Attributes[coreauth.AttributeFilePriority] == "true") != tc.wantInherited {
			t.Fatalf("priority=%d: persisted auth=%#v", tc.priority, persisted)
		}
	}
}

func TestPatchAuthFileFieldsUpdatesHeadersAndNote(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	auth := &coreauth.Auth{
		ID:         "auth-1",
		Provider:   "claude",
		FileName:   "claude.json",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{"header:X-Keep": "old", "header:X-Remove": "old"},
		Metadata: map[string]any{
			"headers": map[string]any{"X-Keep": "old", "X-Remove": "old"},
			"note":    "old note",
		},
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
	}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("register auth: %v", err)
	}

	h := &Handler{authManager: manager}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(
		http.MethodPatch,
		"/auth-files/fields",
		bytes.NewBufferString(`{"name":"auth-1","headers":{"X-New":"new","X-Remove":""},"note":" updated note "}`),
	)
	c.Request.Header.Set("Content-Type", "application/json")

	h.PatchAuthFileFields(c)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}

	updated, ok := manager.GetByID("auth-1")
	if !ok {
		t.Fatal("updated auth not found")
	}
	headers := coreauth.ExtractCustomHeadersFromMetadata(updated.Metadata)
	if headers["X-Keep"] != "old" || headers["X-New"] != "new" {
		t.Fatalf("headers not merged: %#v", headers)
	}
	if _, exists := headers["X-Remove"]; exists {
		t.Fatalf("empty header was not removed: %#v", headers)
	}
	if updated.Attributes["header:X-Keep"] != "old" || updated.Attributes["header:X-New"] != "new" {
		t.Fatalf("attributes not synced: %#v", updated.Attributes)
	}
	if _, exists := updated.Attributes["header:X-Remove"]; exists {
		t.Fatalf("removed header attribute remains: %#v", updated.Attributes)
	}
	if updated.Metadata["note"] != "updated note" {
		t.Fatalf("note = %#v", updated.Metadata["note"])
	}
}

func TestPatchAuthFileFieldsRejectsRestrictedHeader(t *testing.T) {
	for _, headerName := range []string{"Authorization", "Api-Key"} {
		t.Run(
			headerName, func(t *testing.T) {
				manager := coreauth.NewManager(nil, nil, nil)
				auth := &coreauth.Auth{
					ID:        "auth-1",
					Provider:  "claude",
					FileName:  "claude.json",
					Status:    coreauth.StatusActive,
					Metadata:  map[string]any{},
					CreatedAt: time.Now(),
					UpdatedAt: time.Now(),
				}
				if _, err := manager.Register(context.Background(), auth); err != nil {
					t.Fatalf("register auth: %v", err)
				}

				h := &Handler{authManager: manager}
				recorder := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(recorder)
				body, errMarshal := json.Marshal(
					map[string]any{
						"name":    "auth-1",
						"headers": map[string]string{headerName: "secret"},
					},
				)
				if errMarshal != nil {
					t.Fatalf("marshal request: %v", errMarshal)
				}
				c.Request = httptest.NewRequest(http.MethodPatch, "/auth-files/fields", bytes.NewReader(body))
				c.Request.Header.Set("Content-Type", "application/json")

				h.PatchAuthFileFields(c)
				if recorder.Code != http.StatusBadRequest {
					t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
				}
				updated, ok := manager.GetByID("auth-1")
				if !ok {
					t.Fatal("updated auth not found")
				}
				if headers := coreauth.ExtractCustomHeadersFromMetadata(updated.Metadata); len(headers) != 0 {
					t.Fatalf("restricted header persisted: %#v", headers)
				}
			},
		)
	}
}

func TestPatchAuthFileFieldsAllowsPrivateProxyURL(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	auth := &coreauth.Auth{
		ID:       "auth-1",
		Provider: "claude",
		FileName: "claude.json",
		Status:   coreauth.StatusActive,
		Metadata: map[string]any{},
	}
	if _, err := manager.Register(context.Background(), auth); err != nil {
		t.Fatalf("register auth: %v", err)
	}

	h := &Handler{authManager: manager}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(
		http.MethodPatch,
		"/auth-files/fields",
		bytes.NewBufferString(`{"name":"auth-1","proxy_url":"http://127.0.0.1:8080"}`),
	)
	c.Request.Header.Set("Content-Type", "application/json")

	h.PatchAuthFileFields(c)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200, body = %s", recorder.Code, recorder.Body.String())
	}
	updated, ok := manager.GetByID("auth-1")
	if !ok {
		t.Fatal("updated auth not found")
	}
	if updated.ProxyURL != "http://127.0.0.1:8080" {
		t.Fatalf("proxy URL = %q", updated.ProxyURL)
	}
}

func tempConfigPath(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("{}\n"), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func TestPatchAPIKeyAliasRejectsInvalidKey(t *testing.T) {
	h := &Handler{cfg: &config.Config{}, configFilePath: tempConfigPath(t)}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(
		http.MethodPatch,
		"/api-key-aliases",
		bytes.NewBufferString(`{"key":"bad key","alias":"valid_alias"}`),
	)
	c.Request.Header.Set("Content-Type", "application/json")

	h.PatchAPIKeyAlias(c)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	if h.cfg.APIKeyAliases != nil {
		t.Fatalf("aliases mutated: %#v", h.cfg.APIKeyAliases)
	}
}

func TestPatchAPIKeyAliasAcceptsValidKey(t *testing.T) {
	h := &Handler{cfg: &config.Config{}, configFilePath: tempConfigPath(t)}
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(
		http.MethodPatch,
		"/api-key-aliases",
		bytes.NewBufferString(`{"key":"sk-valid123","alias":"valid_alias"}`),
	)
	c.Request.Header.Set("Content-Type", "application/json")

	h.PatchAPIKeyAlias(c)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", recorder.Code, recorder.Body.String())
	}
	if h.cfg.APIKeyAliases["sk-valid123"] != "valid_alias" {
		t.Fatalf("alias not stored: %#v", h.cfg.APIKeyAliases)
	}
}

func TestPatchAuthFileFieldsPreservesUnchangedRequestRules(t *testing.T) {
	const valid = `{"status":429,"action":"continue","match":["limit"],"future":{"enabled":true}}`
	for _, field := range []string{"request_scoped_errors", "request-scoped-errors"} {
		for _, test := range []struct {
			name, original, requested string
			wantOK                    bool
		}{
			{
				"unchanged inert rows and new rule", `[{}, {"status":0,"action":"legacy","match":[""]}]`,
				`[{}, {"match":[""],"action":"legacy","status":0}, ` + valid + `]`, true,
			},
			{
				"reordered inert rows", `[{}, {"status":0,"action":"legacy"}]`,
				`[{"action":"legacy","status":0}, ` + valid + `, {}]`, true,
			},
			{"duplicate original rows", `[{}, {}]`, `[{}, ` + valid + `, {}]`, true},
			{"new duplicate inert row", `[{}]`, `[{}, {}, ` + valid + `]`, false},
			{"new inert row", `[]`, `[{}, ` + valid + `]`, false},
			{"changed inert row", `[{}]`, `[{"status":503}, ` + valid + `]`, false},
			{"new invalid regex", `[]`, `[{"status":429,"action":"continue","match-regexr":["["]}]`, false},
			{"new empty match", `[]`, `[{"status":429,"action":"continue","match":[""]}]`, false},
			{"literal whitespace match", `[]`, `[{"status":429,"action":"continue","match":[" "]}]`, true},
			{"literal whitespace regex", `[]`, `[{"status":429,"action":"continue","match-regexr":[" "]}]`, true},
			{"normalized action spelling", `[]`, `[{"status":429,"action":" CONTINUE ","match":["limit"]}]`, true},
			{"unknown action", `[]`, `[{"status":429,"action":"future","match":["limit"]}]`, false},
			{"replaced opaque policy", `{"future":true}`, `[` + valid + `]`, true},
			{"clear opaque policy", `{"future":true}`, `[]`, true},
			{"clear legacy rules", `[{}, {"status":0}]`, `[]`, true},
			{"null row", `[null]`, `[null, ` + valid + `]`, false},
		} {
			t.Run(
				field+"/"+test.name, func(t *testing.T) {
					store := &memoryAuthStore{}
					manager := coreauth.NewManager(store, nil, nil)
					var original any
					if err := json.Unmarshal([]byte(test.original), &original); err != nil {
						t.Fatal(err)
					}
					metadata := map[string]any{field: original, "fixture_extension": "preserved"}
					auth := &coreauth.Auth{
						ID: "fixture-rules", Provider: "codex", FileName: "fixture.json", Status: coreauth.StatusActive,
						Metadata: metadata,
					}
					if _, err := manager.Register(context.Background(), auth); err != nil {
						t.Fatal(err)
					}
					initial, ok := manager.GetByID(auth.ID)
					if !ok {
						t.Fatal("registered credential missing")
					}
					originalJSON, err := json.Marshal(initial.Metadata)
					if err != nil {
						t.Fatal(err)
					}
					published := 0
					h := &Handler{
						authManager: manager, postAuthPersistHook: func(context.Context, *coreauth.Auth) error {
							published++
							return nil
						},
					}
					recorder := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(recorder)
					c.Request = httptest.NewRequest(
						http.MethodPatch, "/auth-files/fields", bytes.NewBufferString(
							fmt.Sprintf(
								`{"name":"fixture.json","auth-index":"fixture-rules",%q:%s}`, field, test.requested,
							),
						),
					)
					c.Request.Header.Set("Content-Type", "application/json")
					h.PatchAuthFileFields(c)
					wantStatus := http.StatusBadRequest
					if test.wantOK {
						wantStatus = http.StatusOK
					}
					if recorder.Code != wantStatus {
						t.Fatalf("status=%d, want %d; response=%s", recorder.Code, wantStatus, recorder.Body.String())
					}
					updated, ok := manager.GetByID(auth.ID)
					if !ok {
						t.Fatal("updated credential missing")
					}
					store.mu.Lock()
					persisted := store.items[auth.ID]
					store.mu.Unlock()
					for name, record := range map[string]*coreauth.Auth{"runtime": updated, "persisted": persisted} {
						if record == nil {
							t.Fatalf("%s credential missing", name)
						}
						actual, errMarshal := json.Marshal(record.Metadata)
						if errMarshal != nil {
							t.Fatal(errMarshal)
						}
						if !test.wantOK {
							if !bytes.Equal(actual, originalJSON) || published != 0 {
								t.Fatalf(
									"rejected request changed %s state: %s; publications=%d", name, actual, published,
								)
							}
							continue
						}
						var requested []any
						if err = json.Unmarshal([]byte(test.requested), &requested); err != nil {
							t.Fatal(err)
						}
						expected := map[string]any{"fixture_extension": "preserved"}
						if len(requested) > 0 {
							expected["request_scoped_errors"] = requested
						}
						wanted, errMarshal := json.Marshal(expected)
						if errMarshal != nil {
							t.Fatal(errMarshal)
						}
						if !bytes.Equal(actual, wanted) || published != 1 {
							t.Fatalf("%s rules=%s, want %s; publications=%d", name, actual, wanted, published)
						}
					}
				},
			)
		}
	}
}
