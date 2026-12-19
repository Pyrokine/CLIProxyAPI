package auth

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	internalauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

func TestFileTokenStoreMigratesScopedRelativeDirectory(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("scoped", 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(
		filepath.Join("scoped", "7"), []byte(`{"type":"provider","account_id":"7","note":"keep"}`), 0o600,
	); err != nil {
		t.Fatal(err)
	}
	store := NewFileTokenStore()
	store.SetBaseDir(t.TempDir())
	record := &cliproxyauth.Auth{
		ID: "7", Provider: "provider",
		Metadata: map[string]any{"type": "provider", "account_id": "7", "access_token": "new"},
	}
	path, err := store.SaveWithBaseDir(t.Context(), "scoped", record)
	if err != nil || path != filepath.Join(
		"scoped", "7.json",
	) || record.FileName != "7.json" || record.Metadata["note"] != "keep" {
		t.Fatalf("scoped relative migration = %q, %#v, %v", path, record, err)
	}
	if _, err := os.Stat(filepath.Join("scoped", "7")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("scoped legacy credential remains: %v", err)
	}
	for _, name := range []string{".", "..", "nested/", "../escape"} {
		if _, err := store.SaveWithBaseDir(
			t.Context(), "scoped",
			&cliproxyauth.Auth{ID: "valid", FileName: name, Metadata: map[string]any{"type": "provider"}},
		); err == nil {
			t.Fatalf("invalid explicit file name %q accepted", name)
		}
	}
}

func TestFileTokenStoreCanonicalNameAndLegacyMigration(t *testing.T) {
	for _, name := range []string{"7", "step-4dfe33e3", "team/account", "mixed.JSON"} {
		t.Run(
			name, func(t *testing.T) {
				dir := t.TempDir()
				store := NewFileTokenStore()
				store.SetBaseDir(dir)
				record := &cliproxyauth.Auth{
					ID: name, Provider: "provider",
					Metadata: map[string]any{"type": "provider", "account_id": "7", "access_token": "new"},
				}
				path, err := store.Save(t.Context(), record)
				wantName := cliproxyauth.EnsureAuthJSONFileName(name)
				if err != nil || path != filepath.Join(
					dir, wantName,
				) || record.FileName != wantName || record.ID != name {
					t.Fatalf("saved path/record/error = %q/%#v/%v", path, record, err)
				}
				listed, err := store.List(WithPluginAuthParser(t.Context(), nil))
				if err != nil || len(listed) != 1 || listed[0].FileName != wantName {
					t.Fatalf("reload = %#v, %v", listed, err)
				}
				deleteID := name
				if filepath.Dir(name) != "." {
					deleteID = path
				}
				if err := store.Delete(t.Context(), deleteID); err != nil {
					t.Fatal(err)
				}
				if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("canonical delete = %v", err)
				}
			},
		)
	}
	dir := t.TempDir()
	store := NewFileTokenStore()
	store.SetBaseDir(dir)
	legacy := filepath.Join(dir, "7")
	if err := os.WriteFile(
		legacy, []byte(`{"type":"provider","account_id":"7","note":"keep","access_token":"old"}`), 0o600,
	); err != nil {
		t.Fatal(err)
	}
	record := &cliproxyauth.Auth{
		ID: "7", Provider: "provider",
		Metadata: map[string]any{"type": "provider", "account_id": "7", "access_token": "new"},
	}
	ctx, cleanup := cliproxyauth.DeferAuthFileCleanup(t.Context())
	path, err := store.Save(ctx, record)
	if err != nil || path != legacy+".json" ||
		record.Metadata["note"] != "keep" || record.Metadata["access_token"] != "new" {
		t.Fatalf("migration = %q, %#v, %v", path, record.Metadata, err)
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Fatalf("legacy removed before runtime publication: %v", err)
	}
	if err := os.WriteFile(
		legacy, []byte(`{"type":"provider","account_id":"7","access_token":"concurrent"}`), 0o600,
	); err != nil {
		t.Fatal(err)
	}
	if err := cleanup(t.Context()); err == nil {
		t.Fatal("concurrent legacy replacement was not reported")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("new credential lost on cleanup conflict: %v", err)
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Fatalf("newer legacy credential lost: %v", err)
	}
}

const fileTokenStoragePayload = `{"type":"provider","account_id":"same-account","access_token":"synthetic"}`

type fileTokenStorageWithChannel struct {
	Completion chan struct{}
}

func (*fileTokenStorageWithChannel) SaveTokenToFile(path string) error {
	return os.WriteFile(
		path, []byte(fileTokenStoragePayload), 0o600,
	)
}

func TestFileTokenStoreOrdinarySaveDoesNotRequireJSONStorage(t *testing.T) {
	for _, mode := range []string{"derived-path", "explicit-path", "replace-canonical", "invalid-legacy"} {
		t.Run(
			mode, func(t *testing.T) {
				dir := t.TempDir()
				store := NewFileTokenStore()
				store.SetBaseDir(dir)
				record := &cliproxyauth.Auth{
					ID: "account", Provider: "provider",
					Storage:  &fileTokenStorageWithChannel{Completion: make(chan struct{})},
					Metadata: map[string]any{"type": "provider", "account_id": "same-account"},
				}
				path := filepath.Join(dir, "account.json")
				if mode != "derived-path" {
					path = filepath.Join(dir, "chosen.json")
					record.Attributes = map[string]string{cliproxyauth.AttributePath: path}
				}
				if mode == "replace-canonical" {
					if err := os.WriteFile(
						path, []byte(`{"type":"provider","account_id":"old-account","note":"replace-me"}`), 0o600,
					); err != nil {
						t.Fatal(err)
					}
				}
				if mode == "invalid-legacy" {
					if err := os.WriteFile(
						filepath.Join(dir, "account"), []byte("unrelated contents"), 0o600,
					); err != nil {
						t.Fatal(err)
					}
				}
				if saved, err := store.Save(t.Context(), record); err != nil || saved != path {
					t.Fatalf("caller-owned TokenStorage Save = %q, %v", saved, err)
				}
				raw, err := os.ReadFile(path)
				if err != nil || string(raw) != fileTokenStoragePayload {
					t.Fatalf("TokenStorage output = %s, %v", raw, err)
				}
			},
		)
	}
}

func TestFileTokenStoreOrdinarySaveIgnoresUnrelatedLegacy(t *testing.T) {
	for _, legacy := range []struct{ name, payload string }{
		{"other-provider", `{"type":"other-provider","account_id":"same-account"}`},
		{"other-account", `{"type":"provider","account_id":"other-account"}`},
		{
			"other-organization",
			`{"type":"provider","account_id":"same-account","organization_uuid":"other-organization"}`,
		},
		{"other-email", `{"type":"provider","email":"other@example.invalid"}`},
		{"missing-provider", `{"account_id":"same-account"}`},
		{"unidentified", `{"type":"provider","note":"unidentified"}`},
		{"organization-only", `{"type":"provider","organization_uuid":"same-organization"}`},
	} {
		for _, replace := range []bool{false, true} {
			mode := "create"
			if replace {
				mode = "replace"
			}
			t.Run(
				legacy.name+"/"+mode, func(t *testing.T) {
					dir := t.TempDir()
					legacyPath := filepath.Join(dir, "account")
					if err := os.WriteFile(legacyPath, []byte(legacy.payload), 0o600); err != nil {
						t.Fatal(err)
					}
					path := filepath.Join(dir, "chosen.json")
					if replace {
						if err := os.WriteFile(
							path, []byte(`{"type":"provider","account_id":"previous-account","note":"replace-me"}`),
							0o600,
						); err != nil {
							t.Fatal(err)
						}
					}
					store := NewFileTokenStore()
					store.SetBaseDir(dir)
					record := &cliproxyauth.Auth{
						ID: "account", Provider: "provider",
						Attributes: map[string]string{cliproxyauth.AttributePath: path},
						Storage:    &fileTokenStorageWithChannel{Completion: make(chan struct{})},
						Metadata: map[string]any{
							"type": "provider", "account_id": "same-account", "organization_uuid": "same-organization",
							"email": "same@example.invalid",
						},
					}
					if saved, err := store.Save(t.Context(), record); err != nil || saved != path {
						t.Fatalf("unrelated legacy blocked ordinary Save: %q, %v", saved, err)
					}
					if raw, err := os.ReadFile(path); err != nil || string(raw) != fileTokenStoragePayload {
						t.Fatalf("saved Storage content = %s, %v", raw, err)
					}
					if raw, err := os.ReadFile(legacyPath); err != nil || string(raw) != legacy.payload {
						t.Fatalf("unrelated legacy changed: %s, %v", raw, err)
					}
				},
			)
		}
	}
}

func TestFileTokenStoreMigrationPropagatesStorageIdentityError(t *testing.T) {
	dir := t.TempDir()
	legacyPath := filepath.Join(dir, "account")
	legacy := `{"type":"provider","account_id":"same-account","note":"keep"}`
	if err := os.WriteFile(legacyPath, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	store := NewFileTokenStore()
	store.SetBaseDir(dir)
	path := filepath.Join(dir, "chosen.json")
	record := &cliproxyauth.Auth{
		ID: "account", Provider: "provider", Attributes: map[string]string{cliproxyauth.AttributePath: path},
		Storage:  &fileTokenStorageWithChannel{Completion: make(chan struct{})},
		Metadata: map[string]any{"account_id": "same-account"},
	}
	saved, err := store.Save(t.Context(), record)
	var unsupported *json.UnsupportedTypeError
	if saved != "" || !errors.As(err, &unsupported) {
		t.Fatalf("matching migration lost Storage identity error: %q, %v", saved, err)
	}
	if raw, err := os.ReadFile(legacyPath); err != nil || string(raw) != legacy {
		t.Fatalf("failed migration changed legacy: %s, %v", raw, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed migration published canonical file: %v", err)
	}
}

func TestAuthFileIdentityMatchesPrechecksKnownConflicts(t *testing.T) {
	type identityConflict struct {
		name       string
		provider   string
		metadata   map[string]any
		attributes map[string]string
		existing   map[string]any
	}
	tests := []identityConflict{
		{"provider", "provider", nil, nil, map[string]any{"type": "other-provider"}},
		{"metadata-provider", "", map[string]any{"type": "provider"}, nil, map[string]any{"type": "other-provider"}},
		{"empty-provider", "", map[string]any{"type": nil}, nil, map[string]any{"type": "provider"}},
		{"missing-provider", "provider", nil, nil, map[string]any{"account_id": "same-account"}},
		{
			"email", "provider", map[string]any{"email": "same@example.invalid"}, nil,
			map[string]any{"type": "provider", "email": "other@example.invalid"},
		},
		{
			"explicit-attributes-email", "provider", map[string]any{"email": ""},
			map[string]string{"email": "same@example.invalid"},
			map[string]any{"type": "provider", "email": "other@example.invalid"},
		},
	}
	for _, key := range []string{
		"account_id", "account_uuid", "sub", "user_id", "uid", "user_name", "organization_uuid", "organization_id",
	} {
		tests = append(
			tests, identityConflict{
				key, "provider", map[string]any{key: "same"}, nil, map[string]any{"type": "provider", key: "other"},
			},
		)
	}
	for _, test := range tests {
		t.Run(
			test.name, func(t *testing.T) {
				record := &cliproxyauth.Auth{
					ID: "account", Provider: test.provider, Metadata: test.metadata, Attributes: test.attributes,
					Storage: &fileTokenStorageWithChannel{Completion: make(chan struct{})},
				}
				for _, requireIdentity := range []bool{false, true} {
					if matched, err := cliproxyauth.AuthFileIdentityMatches(
						record, test.existing, requireIdentity,
					); err != nil || matched {
						t.Fatalf("known identity conflict = %t, %v", matched, err)
					}
				}
			},
		)
	}
	storage := &struct {
		cliproxyauth.TokenStorage `json:"-"`
		Type                      string `json:"type"`
		Account                   string `json:"account_id"`
		Email                     string `json:"email"`
	}{
		TokenStorage: &fileTokenStorageWithChannel{}, Type: "provider", Account: "same-account",
		Email: "storage@example.invalid",
	}
	record := &cliproxyauth.Auth{
		ID: "account", Storage: storage, Attributes: map[string]string{"email": "attribute@example.invalid"},
	}
	existing := map[string]any{"type": "provider", "account_id": "same-account", "email": "STORAGE@example.invalid"}
	if matched, err := cliproxyauth.AuthFileIdentityMatches(record, existing, true); err != nil || !matched {
		t.Fatalf("Storage identity was rejected by non-authoritative attributes: %t, %v", matched, err)
	}
}

func TestFileTokenStoreExplicitCanonicalReplacement(t *testing.T) {
	for _, account := range []string{"old-account", "new-account"} {
		t.Run(
			account, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "chosen.json")
				if err := os.WriteFile(
					path,
					[]byte(`{"type":"provider","account_id":"old-account","note":"remove-me","cloak_cache_ttl":"1h"}`),
					0o600,
				); err != nil {
					t.Fatal(err)
				}
				store := NewFileTokenStore()
				store.SetBaseDir(dir)
				record := &cliproxyauth.Auth{
					ID: "account", Provider: "provider",
					Attributes: map[string]string{cliproxyauth.AttributePath: path},
					Metadata: map[string]any{
						"type": "provider", "account_id": account, "access_token": "new-synthetic",
					},
				}
				if saved, err := store.Save(t.Context(), record); err != nil || saved != path {
					t.Fatalf("explicit replacement = %q, %v", saved, err)
				}
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				metadata, err := cliproxyauth.DecodeCredentialMetadata(raw)
				if err != nil || metadata["account_id"] != account || metadata["access_token"] != "new-synthetic" {
					t.Fatalf("replacement metadata = %#v, %v", metadata, err)
				}
				for _, field := range []string{"note", "cloak_cache_ttl"} {
					if _, exists := metadata[field]; exists {
						t.Fatalf("ordinary Save restored omitted field %s", field)
					}
				}
			},
		)
	}
}

func TestFileTokenStoreDeleteReturnedPath(t *testing.T) {
	for _, mode := range []string{
		"relative-base", "absolute-base", "relative-explicit", "absolute-explicit", "relative-scoped",
		"absolute-scoped",
	} {
		for _, deletion := range []string{"ordinary", "conditional", "absolute-version"} {
			t.Run(
				mode+"/"+deletion, func(t *testing.T) {
					t.Chdir(t.TempDir())
					dir := "auths"
					if mode == "absolute-base" {
						dir = t.TempDir()
					}
					store := NewFileTokenStore()
					store.SetBaseDir(dir)
					record := &cliproxyauth.Auth{
						ID: "account.json", Provider: "provider", Metadata: map[string]any{"type": "provider"},
					}
					if mode == "relative-explicit" || mode == "absolute-explicit" {
						path := filepath.Join("explicit", "chosen.json")
						if mode == "absolute-explicit" {
							path = filepath.Join(t.TempDir(), "chosen.json")
						}
						record.Attributes = map[string]string{cliproxyauth.AttributePath: path}
					}
					var path string
					var err error
					if mode == "relative-scoped" || mode == "absolute-scoped" {
						scoped := "scoped"
						if mode == "absolute-scoped" {
							scoped = t.TempDir()
						}
						path, err = store.SaveWithBaseDir(t.Context(), scoped, record)
					} else {
						path, err = store.Save(t.Context(), record)
					}
					if err != nil {
						t.Fatal(err)
					}
					if deletion == "ordinary" {
						if err := store.Delete(t.Context(), path); err != nil {
							t.Fatal(err)
						}
					} else {
						version, err := cliproxyauth.ReadPersistedVersion(path)
						if err != nil {
							t.Fatal(err)
						}
						if deletion == "absolute-version" {
							version.Path, err = filepath.Abs(version.Path)
							if err != nil {
								t.Fatal(err)
							}
						}
						if deleted, err := store.DeleteIfVersion(t.Context(), path, version); err != nil || !deleted {
							t.Fatalf("DeleteIfVersion(%q) = %v, %v", path, deleted, err)
						}
					}
					if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("saved credential remains after deletion: %v", err)
					}
				},
			)
		}
	}
}

func TestFileTokenStorePreservesExplicitPathAndExactDelete(t *testing.T) {
	dir := t.TempDir()
	store := NewFileTokenStore()
	store.SetBaseDir(dir)
	path := filepath.Join(dir, "explicit")
	record := &cliproxyauth.Auth{
		ID: "7", Attributes: map[string]string{"path": path}, Metadata: map[string]any{"type": "provider"},
	}
	if saved, err := store.Save(t.Context(), record); err != nil || saved != path || record.FileName != "explicit" {
		t.Fatalf("explicit path = %q, %q, %v", saved, record.FileName, err)
	}
	if err := os.WriteFile(path+".json", []byte(`{"type":"provider"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(t.Context(), "explicit"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path + ".json"); err != nil {
		t.Fatalf("exact delete removed canonical sibling: %v", err)
	}
}

func TestFileTokenStorePersistsAdjacentLargeIntegerReplacement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "codex-number.json")
	if err := os.WriteFile(
		path,
		[]byte(`{"type":"codex","access_token":"synthetic","credential_serial":9007199254740992,"disabled":false}`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	store := NewFileTokenStore()
	store.SetBaseDir(dir)
	ctx := WithPluginAuthParser(context.Background(), nil)
	auths, err := store.List(ctx)
	if err != nil || len(auths) != 1 {
		t.Fatalf("read source: count=%d err=%v", len(auths), err)
	}
	auths[0].Metadata["credential_serial"] = json.Number("9007199254740993")
	if _, err := store.Save(ctx, auths[0]); err != nil {
		t.Fatal(err)
	}
	auths, err = store.List(ctx)
	if err != nil || len(auths) != 1 ||
		auths[0].Metadata["credential_serial"] != json.Number("9007199254740993") {
		t.Fatalf("changed exact material was not persisted: %v", err)
	}
}

func TestFileTokenStoreQuotaMaterialIdentity(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "codex-material.json")
	store := NewFileTokenStore()
	store.SetBaseDir(dir)
	ctx := WithPluginAuthParser(context.Background(), nil)
	var previous string
	for _, serial := range []string{"7", "9007199254740992", "9007199254740993"} {
		raw := []byte(
			(`{"type":"codex","access_token":"synthetic","priority":7,` +
				`"request-retry":1,"credential_serial":`) +
				serial +
				`}`,
		)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		auths, err := store.List(ctx)
		if err != nil || len(auths) != 1 {
			t.Fatalf("read exact source: count=%d err=%v", len(auths), err)
		}
		auth := auths[0]
		revision, equivalent, err := cliproxyauth.QuotaCredentialRevisions(auth)
		if err != nil || revision == previous || slices.Contains(
			equivalent, auth.Attributes[cliproxyauth.PersistedSHA256Attribute],
		) != (serial == "7") {
			t.Fatalf("source material or numeric legacy isolation changed: %v", err)
		}
		auth.Disabled = true
		auth.Metadata["disabled"] = true
		if _, err := store.Save(ctx, auth); err != nil {
			t.Fatal(err)
		}
		auths, err = store.List(ctx)
		if err != nil || len(auths) != 1 {
			t.Fatalf("read status update: count=%d err=%v", len(auths), err)
		}
		after, _, err := cliproxyauth.QuotaCredentialRevisions(auths[0])
		if err != nil || after != revision || auths[0].Attributes["priority"] != "7" {
			t.Fatalf("status persistence changed exact material or priority: %v", err)
		}
		previous = revision
	}
}

func TestFileTokenStoreDeleteIfVersionPreservesNewerCredential(t *testing.T) {
	dir := t.TempDir()
	store := NewFileTokenStore()
	store.SetBaseDir(dir)
	auth := &cliproxyauth.Auth{
		ID:       "versioned.json",
		FileName: "versioned.json",
		Metadata: map[string]any{"type": "codex", "token": "old"},
	}
	path, errSave := store.Save(context.Background(), auth)
	if errSave != nil {
		t.Fatalf("Save() error = %v", errSave)
	}
	oldVersion, errVersion := cliproxyauth.ReadPersistedVersion(path)
	if errVersion != nil {
		t.Fatalf("ReadPersistedVersion() error = %v", errVersion)
	}
	t.Run(
		"transient-absence", func(t *testing.T) {
			_, unlock, err := internalauth.LockTokenFile(t.Context(), path)
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()
			captured, matched, err := cliproxyauth.CaptureFileIfVersion(path, oldVersion)
			if err != nil || !matched || captured == nil {
				t.Fatalf("capture fixture version = %t, %v", matched, err)
			}
			defer func() {
				if err := captured.Rollback(); err != nil {
					t.Error(err)
				}
			}()
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
			deleted, err := store.DeleteIfVersion(ctx, auth.ID, oldVersion)
			cancel()
			if deleted || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("transient absence bypassed the deletion lock: (%t, %v)", deleted, err)
			}
			disabled := auth.Clone()
			disabled.Disabled = true
			ctx, cancel = context.WithTimeout(t.Context(), 30*time.Millisecond)
			saved, err := store.Save(ctx, disabled)
			cancel()
			if saved != "" || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("transient absence bypassed the disabled update lock: (%q, %v)", saved, err)
			}
		},
	)
	newRaw := []byte(`{"type":"codex","token":"new"}`)
	if errWrite := os.WriteFile(path, newRaw, 0o600); errWrite != nil {
		t.Fatalf("write newer credential: %v", errWrite)
	}
	deleted, errDelete := store.DeleteIfVersion(context.Background(), auth.ID, oldVersion)
	if errDelete != nil || deleted {
		t.Fatalf("DeleteIfVersion(old) = (%t, %v), want preserved", deleted, errDelete)
	}
	current, errRead := os.ReadFile(path)
	if errRead != nil || string(current) != string(newRaw) {
		t.Fatalf("newer credential changed: %q, %v", current, errRead)
	}
	newVersion, errVersion := cliproxyauth.ReadPersistedVersion(path)
	if errVersion != nil {
		t.Fatalf("ReadPersistedVersion(new) error = %v", errVersion)
	}
	deleted, errDelete = store.DeleteIfVersion(context.Background(), auth.ID, newVersion)
	if errDelete != nil || !deleted {
		t.Fatalf("DeleteIfVersion(new) = (%t, %v), want deleted", deleted, errDelete)
	}
	if _, errStat := os.Stat(path); !errors.Is(errStat, os.ErrNotExist) {
		t.Fatalf("matched credential still exists: %v", errStat)
	}
}

func TestFileTokenStoreListUsesRelativeIDWithRelativeBaseDir(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	if errMkdir := os.Mkdir("auth", 0o700); errMkdir != nil {
		t.Fatal(errMkdir)
	}
	if errWrite := os.WriteFile(
		filepath.Join("auth", "shared.json"),
		[]byte(`{"type":"codex","refresh_token":"refresh"}`),
		0o600,
	); errWrite != nil {
		t.Fatal(errWrite)
	}
	store := NewFileTokenStore()
	store.SetBaseDir("auth")
	auths, errList := store.List(context.Background())
	if errList != nil {
		t.Fatal(errList)
	}
	if len(auths) != 1 || auths[0] == nil || auths[0].ID != "shared.json" {
		t.Fatalf("FileTokenStore.List() = %#v", auths)
	}
}

func TestFileTokenStoreListAppliesBuiltInFilePriority(t *testing.T) {
	for _, test := range []struct {
		name     string
		priority string
		want     string
	}{
		{name: "numeric", priority: "5", want: "5"},
		{name: "string", priority: `" 8 "`, want: "8"},
		{name: "invalid", priority: `"invalid"`},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "codex.json")
				if err := os.WriteFile(
					path, []byte(`{"type":"codex","priority":`+test.priority+`}`), 0o600,
				); err != nil {
					t.Fatal(err)
				}
				store := NewFileTokenStore()
				store.SetBaseDir(dir)
				auths, err := store.List(WithPluginAuthParser(context.Background(), nil))
				if err != nil || len(auths) != 1 {
					t.Fatalf("List() = %#v, error = %v", auths, err)
				}
				if got := auths[0].Attributes["priority"]; got != test.want {
					t.Fatalf("priority = %q, want %q", got, test.want)
				}
				_, inherited := auths[0].Attributes[cliproxyauth.AttributeFilePriority]
				if inherited != (test.want != "") {
					t.Fatalf("file priority marker = %t, want %t", inherited, test.want != "")
				}
			},
		)
	}
}

func TestFileTokenStoreRequiresCreationIntentForMissingDisabledCredential(t *testing.T) {
	dir := t.TempDir()
	store := NewFileTokenStore()
	store.SetBaseDir(dir)
	auth := &cliproxyauth.Auth{
		ID:       "disabled.json",
		FileName: "disabled.json",
		Disabled: true,
		Metadata: map[string]any{"type": "codex"},
	}
	path, errSave := store.Save(context.Background(), auth)
	if errSave != nil || path != "" {
		t.Fatalf("runtime Save() path=%q error=%v, want skipped", path, errSave)
	}
	if _, errStat := os.Stat(filepath.Join(dir, auth.FileName)); !errors.Is(errStat, os.ErrNotExist) {
		t.Fatalf("runtime Save() recreated disabled credential: %v", errStat)
	}

	path, errSave = store.Save(cliproxyauth.WithAuthCreationIntent(context.Background()), auth)
	if errSave != nil {
		t.Fatalf("creation Save() error = %v", errSave)
	}
	if path == "" {
		t.Fatal("creation Save() returned an empty path for disabled credential")
	}
	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatalf("read disabled credential: %v", errRead)
	}
	var metadata map[string]any
	if errDecode := json.Unmarshal(raw, &metadata); errDecode != nil {
		t.Fatalf("decode disabled credential: %v", errDecode)
	}
	if disabled, _ := metadata["disabled"].(bool); !disabled {
		t.Fatalf("persisted disabled value = %#v, want true", metadata["disabled"])
	}
	listed, errList := store.List(context.Background())
	if errList != nil {
		t.Fatalf("List() error = %v", errList)
	}
	if len(listed) != 1 || listed[0] == nil || !listed[0].Disabled ||
		listed[0].Status != cliproxyauth.StatusDisabled {
		t.Fatalf("disabled credential round trip = %#v", listed)
	}
}

func TestFileTokenStoreSaveExistingMetadataRefreshesAuthState(t *testing.T) {
	tests := []struct {
		name          string
		existingToken string
		savedToken    string
	}{
		{name: "unchanged content", existingToken: "token", savedToken: "token"},
		{name: "overwritten content", existingToken: "old-token", savedToken: "new-token"},
	}

	for _, testCase := range tests {
		t.Run(
			testCase.name, func(t *testing.T) {
				baseDir := t.TempDir()
				fileName := "antigravity-user.json"
				path := filepath.Join(baseDir, fileName)
				existing := []byte(
					`{"type":"antigravity","access_token":"` + testCase.existingToken + `","disabled":false}`,
				)
				if errWrite := os.WriteFile(path, existing, 0o644); errWrite != nil {
					t.Fatalf("write existing auth file: %v", errWrite)
				}

				store := NewFileTokenStore()
				store.SetBaseDir(baseDir)
				auth := &cliproxyauth.Auth{
					ID: fileName,
					Metadata: map[string]any{
						"type":         "antigravity",
						"access_token": testCase.savedToken,
					},
				}

				savedPath, errSave := store.Save(context.Background(), auth)
				if errSave != nil {
					t.Fatalf("Save() error = %v", errSave)
				}
				if savedPath != path {
					t.Fatalf("Save() path = %q, want %q", savedPath, path)
				}
				if auth.FileName != fileName {
					t.Errorf("FileName = %q, want %q", auth.FileName, fileName)
				}
				for attribute, want := range map[string]string{
					cliproxyauth.AttributePath:          path,
					cliproxyauth.AttributeSource:        path,
					cliproxyauth.AttributeSourceBackend: cliproxyauth.AuthSourceFile,
				} {
					if got := auth.Attributes[attribute]; got != want {
						t.Errorf("attribute %s = %q, want %q", attribute, got, want)
					}
				}
				info, errStat := os.Stat(path)
				if errStat != nil {
					t.Fatalf("stat saved auth file: %v", errStat)
				}
				if runtime.GOOS != "windows" {
					if got := info.Mode().Perm(); got != 0o600 {
						t.Errorf("saved auth mode = %04o, want 0600", got)
					}
				}
				persisted, errRead := os.ReadFile(path)
				if errRead != nil {
					t.Fatalf("read saved auth file: %v", errRead)
				}
				expected := []byte(
					`{"type":"antigravity","access_token":"` + testCase.savedToken + `","disabled":false}`,
				)
				if !util.JSONEqual(persisted, expected) {
					t.Errorf("saved auth file = %s, want JSON equal to %s", persisted, expected)
				}
			},
		)
	}
}

func TestFileTokenStoreSaveWithBaseDirUsesScopedDirectory(t *testing.T) {
	defaultDir := t.TempDir()
	scopedDir := t.TempDir()
	store := NewFileTokenStore()
	store.SetBaseDir(defaultDir)

	scopedRecord := &cliproxyauth.Auth{
		ID:       "scoped.json",
		FileName: "scoped.json",
		Metadata: map[string]any{"type": "codex"},
	}
	scopedPath, err := store.SaveWithBaseDir(context.Background(), scopedDir, scopedRecord)
	if err != nil {
		t.Fatalf("SaveWithBaseDir failed: %v", err)
	}
	if want := filepath.Join(scopedDir, "scoped.json"); scopedPath != want {
		t.Fatalf("saved path = %q, want %q", scopedPath, want)
	}
	if _, err = os.Stat(scopedPath); err != nil {
		t.Fatalf("scoped auth file missing: %v", err)
	}

	defaultRecord := &cliproxyauth.Auth{
		ID:       "default.json",
		FileName: "default.json",
		Metadata: map[string]any{"type": "claude"},
	}
	defaultPath, err := store.Save(context.Background(), defaultRecord)
	if err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	if want := filepath.Join(defaultDir, "default.json"); defaultPath != want {
		t.Fatalf("default saved path = %q, want %q", defaultPath, want)
	}
	if _, err = os.Stat(filepath.Join(defaultDir, "scoped.json")); !os.IsNotExist(err) {
		t.Fatalf("scoped record unexpectedly written to default directory: %v", err)
	}
}

type failingFileTokenStorage struct{}

func (*failingFileTokenStorage) SaveTokenToFile(path string) error {
	if errWrite := os.WriteFile(path, []byte(`{"access_token":"partial"}`), 0o600); errWrite != nil {
		return errWrite
	}
	return errors.New("provider save failed")
}

func TestFileTokenStoreStorageFailurePreservesExistingCredential(t *testing.T) {
	baseDir := t.TempDir()
	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)
	record := &cliproxyauth.Auth{
		ID:       "existing.json",
		FileName: "existing.json",
		Metadata: map[string]any{"type": "codex", "access_token": "old"},
	}
	path, errSave := store.Save(context.Background(), record)
	if errSave != nil {
		t.Fatal(errSave)
	}
	original, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	record.Storage = &failingFileTokenStorage{}
	if _, errSave = store.Save(context.Background(), record); errSave == nil {
		t.Fatal("Save() succeeded after provider candidate write failed")
	}
	current, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	if string(current) != string(original) {
		t.Fatalf("credential changed after failed provider save: %q", current)
	}
}

type cancellingFileTokenStorage struct {
	cancel context.CancelFunc
	saved  bool
}

func (s *cancellingFileTokenStorage) CloneForPersistence() cliproxyauth.TokenStorage {
	copyStorage := *s
	return &copyStorage
}

func (s *cancellingFileTokenStorage) SetMetadata(_ map[string]any) {
	s.cancel()
}

func (s *cancellingFileTokenStorage) SaveTokenToFile(path string) error {
	s.saved = true
	return os.WriteFile(path, []byte(`{"access_token":"unexpected"}`), 0o600)
}

func TestFileTokenStoreSaveRejectsCancelledContext(t *testing.T) {
	baseDir := t.TempDir()
	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	record := &cliproxyauth.Auth{
		ID:       "cancelled.json",
		FileName: "cancelled.json",
		Metadata: map[string]any{"type": "qwen"},
	}

	path, err := store.Save(ctx, record)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Save error = %v, want context.Canceled", err)
	}
	if path != "" {
		t.Fatalf("Save path = %q, want empty", path)
	}
	if _, err = os.Stat(filepath.Join(baseDir, record.FileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled auth file stat error = %v, want os.ErrNotExist", err)
	}
}

func TestFileTokenStoreSaveStopsWhenMetadataSetterCancelsContext(t *testing.T) {
	baseDir := t.TempDir()
	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)
	ctx, cancel := context.WithCancel(context.Background())
	storage := &cancellingFileTokenStorage{cancel: cancel}
	record := &cliproxyauth.Auth{
		ID:       "cancelled-during-metadata.json",
		FileName: "cancelled-during-metadata.json",
		Metadata: map[string]any{"type": "xai"},
		Storage:  storage,
	}

	path, err := store.Save(ctx, record)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Save error = %v, want context.Canceled", err)
	}
	if path != "" {
		t.Fatalf("Save path = %q, want empty", path)
	}
	if storage.saved {
		t.Fatal("SaveTokenToFile was called after context cancellation")
	}
	if _, err = os.Stat(filepath.Join(baseDir, record.FileName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cancelled auth file stat error = %v, want os.ErrNotExist", err)
	}
}

type fileStoreMultiAuthParserFunc func(
	context.Context,
	pluginapi.AuthParseRequest,
) ([]*cliproxyauth.Auth, bool, error)

func (f fileStoreMultiAuthParserFunc) ParseAuth(
	context.Context,
	pluginapi.AuthParseRequest,
) (*cliproxyauth.Auth, bool, error) {
	return nil, false, nil
}

func (f fileStoreMultiAuthParserFunc) ParseAuths(
	ctx context.Context,
	req pluginapi.AuthParseRequest,
) ([]*cliproxyauth.Auth, bool, error) {
	return f(ctx, req)
}

func TestPrepareCodexFileRenewalRejectsFileKey(t *testing.T) {
	store := NewFileTokenStore()
	before := &cliproxyauth.Auth{Provider: "codex", Metadata: map[string]any{"access_token": "first"}}
	after := before.Clone()
	after.Metadata["access_token"] = "second"
	for _, field := range []string{`"auth_kind":"api_key"`, `"api-key":"synthetic"`} {
		raw := []byte(`{"type":"codex","access_token":"first",` + field + `}`)
		_, _, err := store.PrepareCodexFileRenewal(raw, before, after)
		if !errors.Is(err, cliproxyauth.ErrAuthGenerationConflict) {
			t.Fatalf("file changed to an API key: %v", err)
		}
	}
	raw := []byte(`{"type":"codex","access_token":"first","auth_kind":"oauth2","note":"keep"}`)
	if _, next, err := store.PrepareCodexFileRenewal(raw, before, after); err != nil ||
		next.Metadata["note"] != "keep" || next.Metadata["access_token"] != "second" {
		t.Fatalf("OAuth renewal failed or discarded a field: %v", err)
	}
}

func TestPrepareCodexFileRenewalKeepsLatestTransport(t *testing.T) {
	before := &cliproxyauth.Auth{
		Provider:   "codex",
		Attributes: map[string]string{"websockets": "true", "http_to_websockets": "true"},
		Metadata:   map[string]any{"access_token": "first", "websockets": true, "http_to_websockets": true},
	}
	after := before.Clone()
	after.Metadata["access_token"] = "second"
	raw := []byte(`{"type":"codex","access_token":"first","http-to-websockets":false}`)
	payload, next, err := NewFileTokenStore().PrepareCodexFileRenewal(raw, before, after)
	if err != nil {
		t.Fatal(err)
	}
	if next.Attributes["http_to_websockets"] != "false" || next.Metadata["http_to_websockets"] != false ||
		next.Attributes["websockets"] != "" || next.Metadata["websockets"] != nil {
		t.Fatal("old transport settings overrode changes made during renewal")
	}
	disk, err := cliproxyauth.DecodeCredentialMetadata(payload)
	if err != nil || disk["http-to-websockets"] != false || disk["websockets"] != nil ||
		disk["access_token"] != "second" {
		t.Fatalf("renewal altered unrelated file fields: %v", err)
	}
}

func TestIFlowDerivedKeyKeepsOAuthUnlessOverridden(t *testing.T) {
	metadata := map[string]any{"api_key": "derived", "refresh_token": "fixture"}
	for _, test := range []struct{ explicit, want string }{{"", "oauth"}, {"api-key", "apikey"}} {
		metadata["auth_kind"] = test.explicit
		a := &cliproxyauth.Auth{Provider: "iflow", Metadata: metadata}
		ApplyFileAuthKind(a, metadata)
		if a.AuthKind() != test.want {
			t.Fatalf("iFlow kind=%q, want %q", a.AuthKind(), test.want)
		}
	}
}

func TestFileProviderRouting(t *testing.T) {
	for _, tc := range []struct {
		provider                 string
		metadata                 map[string]any
		wantProvider, key, value string
	}{
		{"kimi", map[string]any{"domain": "kimi.ai"}, "kimi-ai", "domain", "kimi.ai"},
		{"kimi.com", map[string]any{"base_url": "https://api.kimi.ai"}, "kimi-ai", "domain", "kimi.ai"},
		{"kimi-ai", map[string]any{"domain": "kimi.com"}, "kimi", "domain", "kimi.com"},
		{"codex", map[string]any{"plan_type": " pro "}, "codex", "plan_type", "pro"},
	} {
		a := &cliproxyauth.Auth{Provider: tc.provider, Metadata: tc.metadata}
		if err := ApplyFileRouting(a); err != nil || a.Provider != tc.wantProvider || a.Attributes[tc.key] != tc.value {
			t.Fatalf("provider=%s, %s=%q, error=%v", a.Provider, tc.key, a.Attributes[tc.key], err)
		}
	}
	a := &cliproxyauth.Auth{Provider: "copilot", Metadata: map[string]any{"username": "account"}}
	if err := ApplyFileRouting(a); err != nil || a.Label != "account" {
		t.Fatalf("Copilot label=%q, error=%v", a.Label, err)
	}
}

func TestFileAuthKindAndRouting(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sample.json")
	data := []byte(`{"type":"sample","auth_kind":"API-KEY","prefix":"/a/b/","email":"test@example.invalid",` +
		`"model-aliases":[{"name":"model","alias":"route"}]}`)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, parserKind, want, prefix string
	}{
		{"native", "", "apikey", ""},
		{"plugin", "", "apikey", "a/b"},
		{"plugin override", "oauth2", "oauth", "a/b"},
		{"plugin private kind", "setup_token", "setup_token", "a/b"},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				parser := fileStoreMultiAuthParserFunc(
					func(context.Context, pluginapi.AuthParseRequest) (
						[]*cliproxyauth.Auth, bool, error,
					) {
						return []*cliproxyauth.Auth{
							{
								ID: "sample.json", Provider: "sample",
								Attributes: map[string]string{"auth_kind": test.parserKind},
							},
						}, test.name != "native", nil
					},
				)
				a, err := NewFileTokenStore().readAuthFile(WithPluginAuthParser(t.Context(), parser), path, dir)
				if err != nil || a == nil {
					t.Fatalf("load: %v", err)
				}
				if a.Attributes["auth_kind"] != test.want || a.Prefix != test.prefix ||
					a.Metadata["auth_kind"] != "API-KEY" {
					t.Fatalf("kind=%q, prefix=%q", a.Attributes["auth_kind"], a.Prefix)
				}
				aliases := cliproxyauth.OAuthModelAliasesFromAttributes(a.Attributes)
				if len(aliases) != 1 || aliases[0].Alias != "route" {
					t.Fatal("missing file routing override")
				}
			},
		)
	}
}

func TestParsePluginAuthFilesRejectsInvalidSourceWeightBeforeParser(t *testing.T) {
	called := false
	parser := fileStoreMultiAuthParserFunc(
		func(
			context.Context,
			pluginapi.AuthParseRequest,
		) ([]*cliproxyauth.Auth, bool, error) {
			called = true
			return []*cliproxyauth.Auth{{ID: "plugin-a", Provider: "plugin"}}, true, nil
		},
	)
	ctx := WithPluginAuthParser(context.Background(), parser)

	_, handled, errParse := ParsePluginAuthFiles(
		ctx,
		"plugin",
		"plugin.json",
		"plugin.json",
		[]byte(`{"type":"plugin","weight":1.5}`),
	)
	if errParse == nil || !handled {
		t.Fatalf("ParsePluginAuthFiles() handled=%t err=%v, want handled weight error", handled, errParse)
	}
	if called {
		t.Fatal("plugin parser called for invalid source weight")
	}
}

func TestParsePluginAuthFilesFiltersInvalidChildWeight(t *testing.T) {
	parser := fileStoreMultiAuthParserFunc(
		func(
			context.Context,
			pluginapi.AuthParseRequest,
		) ([]*cliproxyauth.Auth, bool, error) {
			return []*cliproxyauth.Auth{
				{ID: "invalid", Provider: "plugin", Metadata: map[string]any{"weight": 1.5}},
				{ID: "valid", Provider: "plugin"},
			}, true, nil
		},
	)
	ctx := WithPluginAuthParser(context.Background(), parser)

	auths, handled, errParse := ParsePluginAuthFiles(
		ctx,
		"plugin",
		"plugin.json",
		"plugin.json",
		[]byte(`{"type":"plugin","weight":4}`),
	)
	if errParse != nil || !handled || len(auths) != 1 {
		t.Fatalf("ParsePluginAuthFiles() handled=%t len=%d err=%v", handled, len(auths), errParse)
	}
	if auths[0].ID != "valid" || auths[0].Attributes[cliproxyauth.AttributeWeight] != "4" {
		t.Fatalf("filtered auth = %#v, want valid child with source weight", auths[0])
	}
}

func TestParsePluginAuthFilesRetainsAuthWhenQuotaProofIsUnavailable(t *testing.T) {
	parser := fileStoreMultiAuthParserFunc(
		func(
			context.Context,
			pluginapi.AuthParseRequest,
		) ([]*cliproxyauth.Auth, bool, error) {
			return []*cliproxyauth.Auth{
				{
					ID: "plugin-a", Provider: "plugin",
					Metadata: map[string]any{"serial": float64(9007199254740992)},
				},
			}, true, nil
		},
	)
	ctx := WithPluginAuthParser(context.Background(), parser)
	auths, handled, err := ParsePluginAuthFiles(
		ctx, "plugin", "plugin.json", "plugin.json", []byte(`{"type":"plugin","serial":9007199254740993}`),
	)
	if err != nil || !handled || len(auths) != 1 {
		t.Fatalf(
			"quota proof failure rejected plugin authentication: count=%d, handled=%v, error=%v",
			len(auths),
			handled,
			err,
		)
	}
	if len(auths[0].Attributes[cliproxyauth.PersistedSHA256Attribute]) != 64 {
		t.Fatal("plugin auth lost its full source digest")
	}
	if _, _, err := cliproxyauth.QuotaCredentialRevisions(auths[0]); err == nil {
		t.Fatal("rounded plugin metadata was accepted for quota restoration")
	}
}

func TestParsePluginAuthFilesRetainsPluginPriorityWhenFileValueIsInvalid(t *testing.T) {
	parser := fileStoreMultiAuthParserFunc(
		func(
			context.Context,
			pluginapi.AuthParseRequest,
		) ([]*cliproxyauth.Auth, bool, error) {
			return []*cliproxyauth.Auth{
				{
					ID: "plugin-a", Provider: "plugin",
					Attributes: map[string]string{"priority": "7", cliproxyauth.AttributeFilePriority: "true"},
					Metadata:   map[string]any{"priority": 7},
				},
			}, true, nil
		},
	)
	ctx := WithPluginAuthParser(context.Background(), parser)
	auths, handled, err := ParsePluginAuthFiles(
		ctx, "plugin", "plugin.json", "plugin.json", []byte(`{"type":"plugin","priority":"invalid"}`),
	)
	if err != nil || !handled || len(auths) != 1 {
		t.Fatalf("ParsePluginAuthFiles() = %#v, handled=%t, error=%v", auths, handled, err)
	}
	if auths[0].Attributes["priority"] != "7" || auths[0].Metadata["priority"] != 7 {
		t.Fatalf("plugin priority changed: %+v", auths[0])
	}
	if _, inherited := auths[0].Attributes[cliproxyauth.AttributeFilePriority]; inherited {
		t.Fatal("invalid file priority left an inherited marker")
	}
}

func TestFileTokenStoreSinglePluginResults(t *testing.T) {
	parseFailure := errors.New("plugin parser failed")
	for _, tc := range []struct {
		name     string
		auths    []*cliproxyauth.Auth
		handled  bool
		parseErr error
		wantID   string
	}{
		{name: "handled empty", handled: true},
		{name: "handled nil child", auths: []*cliproxyauth.Auth{nil}, handled: true},
		{
			name: "plugin auth", auths: []*cliproxyauth.Auth{{ID: "plugin-account", Provider: "plugin"}},
			handled: true, wantID: "plugin-account",
		},
		{name: "unhandled", wantID: "plugin.json"},
		{name: "parser error", handled: true, parseErr: parseFailure},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				directory := t.TempDir()
				path := filepath.Join(directory, "plugin.json")
				if err := os.WriteFile(path, []byte(`{"type":"plugin"}`), 0o600); err != nil {
					t.Fatal(err)
				}
				parser := fileStoreMultiAuthParserFunc(
					func(context.Context, pluginapi.AuthParseRequest) (
						[]*cliproxyauth.Auth, bool, error,
					) {
						return tc.auths, tc.handled, tc.parseErr
					},
				)
				auth, err := NewFileTokenStore().readAuthFile(
					WithPluginAuthParser(t.Context(), parser), path, directory,
				)
				if !errors.Is(err, tc.parseErr) {
					t.Fatalf("read plugin auth: error=%v, want %v", err, tc.parseErr)
				}
				if tc.wantID == "" {
					if auth != nil {
						t.Fatalf("empty or failed plugin result produced an auth: %#v", auth)
					}
					return
				}
				if auth == nil || auth.ID != tc.wantID || auth.CreatedAt.IsZero() || auth.UpdatedAt.IsZero() {
					t.Fatalf("read plugin auth = %#v, want %s with file timestamps", auth, tc.wantID)
				}
			},
		)
	}
}

func TestFileTokenStoreOriginalPluginMultiAuthInputs(t *testing.T) {
	for _, tc := range []struct {
		name, provider, fileName, raw string
		disabled, empty               bool
	}{
		{
			"expanded", "gemini-cli", "geminicli.json",
			`{"type":"gemini-cli","headers":{"X-Test":"value"}}`, false, false,
		},
		{"source disabled", "gemini-cli", "geminicli.json", `{"type":"gemini-cli","disabled":true}`, true, false},
		{"handled empty", "codex", "codex.json", `{"type":"codex","access_token":"token"}`, false, true},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				baseDir := t.TempDir()
				path := filepath.Join(baseDir, tc.fileName)
				if err := os.WriteFile(path, []byte(tc.raw), 0o600); err != nil {
					t.Fatal(err)
				}
				previous := currentPluginAuthParser()
				RegisterPluginAuthParser(
					fileStoreMultiAuthParserFunc(
						func(
							_ context.Context, req pluginapi.AuthParseRequest,
						) ([]*cliproxyauth.Auth, bool, error) {
							if req.Provider != tc.provider || req.Path != path || req.FileName != tc.fileName ||
								string(req.RawJSON) != tc.raw {
								t.Fatalf("file context changed: %#v", req)
							}
							if tc.empty {
								return nil, true, nil
							}
							return []*cliproxyauth.Auth{
								{
									ID: "geminicli.json", Provider: "gemini-cli", Metadata: map[string]any{
										"type": "gemini-cli", "headers": map[string]any{"X-Test": "value"},
									},
								},
								nil,
								{
									ID: "geminicli-project-a.json", Provider: "gemini-cli", Metadata: map[string]any{
										"type": "gemini-cli", "project_id": "project-a",
										"headers": map[string]any{"X-Test": "value"},
									},
								},
							}, true, nil
						},
					),
				)
				t.Cleanup(func() { RegisterPluginAuthParser(previous) })
				store := NewFileTokenStore()
				store.SetBaseDir(baseDir)
				auths, err := store.List(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				if tc.empty {
					if len(auths) != 0 {
						t.Fatalf("handled empty fell back to built-in parsing: %#v", auths)
					}
					return
				}
				if len(auths) != 2 {
					t.Fatalf("expanded auth count = %d", len(auths))
				}
				for index, auth := range auths {
					if !cliproxyauth.IsPluginVirtualAuth(auth) ||
						auth.Attributes[cliproxyauth.AttributeVirtualSource] != path ||
						auth.Attributes[cliproxyauth.AttributePath] != path ||
						auth.Attributes[cliproxyauth.AttributeSource] !=
							path ||
						auth.Attributes[("header:"+
							"X-Test")] !=
							"value" {
						t.Fatalf("auth %d source/header context = %#v", index, auth.Attributes)
					}
					if tc.disabled &&
						(!auth.Disabled ||
							auth.Status !=
								cliproxyauth.StatusDisabled ||
							auth.Metadata["disabled"] !=
								true) {
						t.Fatalf("auth %s disabled state = %#v", auth.ID, auth)
					}
				}
				if auths[0].EnsureIndex() == "" || auths[0].EnsureIndex() == auths[1].EnsureIndex() ||
					auths[1].ID != "geminicli-project-a.json" || auths[1].Metadata["project_id"] != "project-a" {
					t.Fatalf("expanded identity/project changed: %#v", auths)
				}
			},
		)
	}
}

func TestFileTokenStoreListExpandsPluginMultiAuths(t *testing.T) {
	baseDir := t.TempDir()
	path := filepath.Join(baseDir, "plugin.json")
	raw := []byte(
		(`{"type":"plugin","disabled":true,"weight":3,"priority":4,"proxy-url":` +
			`"http://proxy.test","headers":{"X-Test":` +
			`"value"}}`),
	)
	if errWrite := os.WriteFile(path, raw, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	parser := fileStoreMultiAuthParserFunc(
		func(
			_ context.Context,
			req pluginapi.AuthParseRequest,
		) ([]*cliproxyauth.Auth, bool, error) {
			if req.Provider != "plugin" || req.Path != path || req.FileName != "plugin.json" {
				t.Fatalf("ParseAuths request = %#v", req)
			}
			return []*cliproxyauth.Auth{
				{
					ID:       "plugin-a",
					Provider: "plugin",
					FileName: req.FileName,
					Metadata: map[string]any{
						"type": "plugin", "account": "a", "request-retry": 2,
						"headers": map[string]any{"X-Test": "value"},
					},
				},
				nil,
				{
					ID:       "plugin-b",
					Provider: "plugin",
					FileName: req.FileName,
					Metadata: map[string]any{
						"type": "plugin", "account": "b", "headers": map[string]any{"X-Test": "value"},
					},
				},
			}, true, nil
		},
	)
	ctx := WithPluginAuthParser(context.Background(), parser)
	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)

	first, errList := store.List(ctx)
	if errList != nil {
		t.Fatal(errList)
	}
	second, errList := store.List(ctx)
	if errList != nil {
		t.Fatal(errList)
	}
	if len(first) != 2 || len(second) != 2 {
		t.Fatalf("List() lengths = %d/%d, want 2/2", len(first), len(second))
	}
	for index := range first {
		if !cliproxyauth.IsPluginVirtualAuth(first[index]) {
			t.Fatalf("auth %s missing plugin virtual marker", first[index].ID)
		}
		if first[index].Attributes[cliproxyauth.AttributeVirtualSource] != path ||
			first[index].Attributes[cliproxyauth.AttributePath] != path ||
			first[index].Attributes[cliproxyauth.AttributeSource] != path {
			t.Fatalf("auth %s source attributes = %#v", first[index].ID, first[index].Attributes)
		}
		if !first[index].Disabled || first[index].Status != cliproxyauth.StatusDisabled {
			t.Fatalf(
				"auth %s disabled/status = %t/%s",
				first[index].ID,
				first[index].Disabled,
				first[index].Status,
			)
		}
		if first[index].Attributes[cliproxyauth.AttributeWeight] != "3" ||
			first[index].Attributes["priority"] != "4" ||
			first[index].Attributes[cliproxyauth.AttributeFilePriority] != "true" ||
			first[index].Metadata["priority"] != float64(4) ||
			first[index].Attributes["header:X-Test"] != "value" ||
			first[index].ProxyURL != "http://proxy.test" {
			t.Fatalf(
				"auth %s inherited values: attributes=%#v proxy=%q",
				first[index].ID,
				first[index].Attributes,
				first[index].ProxyURL,
			)
		}
		if first[index].EnsureIndex() == "" || first[index].EnsureIndex() != second[index].EnsureIndex() {
			t.Fatalf(
				"auth %s indexes = %q/%q, want stable non-empty index",
				first[index].ID,
				first[index].EnsureIndex(),
				second[index].EnsureIndex(),
			)
		}
	}
	if first[0].EnsureIndex() == first[1].EnsureIndex() {
		t.Fatalf("plugin child indexes collide: %q", first[0].EnsureIndex())
	}
	if first[0].Metadata["request_retry"] != 2 {
		t.Fatalf("canonical child metadata = %#v", first[0].Metadata)
	}
	if _, legacy := first[0].Metadata["request-retry"]; legacy {
		t.Fatalf("legacy child metadata was retained: %#v", first[0].Metadata)
	}
}

func TestPluginVirtualAuthPersistenceDoesNotOverwriteSource(t *testing.T) {
	baseDir := t.TempDir()
	path := filepath.Join(baseDir, "plugin.json")
	original := []byte(`{"type":"plugin","accounts":["a","b"],"secret":"source-secret"}`)
	if errWrite := os.WriteFile(path, original, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	parser := fileStoreMultiAuthParserFunc(
		func(
			_ context.Context,
			req pluginapi.AuthParseRequest,
		) ([]*cliproxyauth.Auth, bool, error) {
			return []*cliproxyauth.Auth{
				{
					ID: "plugin-a", Provider: "plugin", FileName: req.FileName,
					Metadata: map[string]any{"type": "plugin", "account": "a"},
				},
				{
					ID: "plugin-b", Provider: "plugin", FileName: req.FileName,
					Metadata: map[string]any{"type": "plugin", "account": "b"},
				},
			}, true, nil
		},
	)
	ctx := WithPluginAuthParser(context.Background(), parser)
	store := NewFileTokenStore()
	store.SetBaseDir(baseDir)
	auths, errList := store.List(ctx)
	if errList != nil || len(auths) != 2 {
		t.Fatalf("List() len=%d err=%v", len(auths), errList)
	}

	auths[0].Metadata["secret"] = "child-overwrite"
	if savedPath, errSave := store.Save(context.Background(), auths[0]); errSave != nil || savedPath != path {
		t.Fatalf("Save(virtual) path=%q err=%v", savedPath, errSave)
	}
	current, errRead := os.ReadFile(path)
	if errRead != nil || string(current) != string(original) {
		t.Fatalf("source changed after direct virtual Save: %s err=%v", current, errRead)
	}

	manager := cliproxyauth.NewManager(store, nil, nil)
	for _, auth := range auths {
		if _, errRegister := manager.Register(
			cliproxyauth.WithSkipPersist(context.Background()), auth,
		); errRegister != nil {
			t.Fatal(errRegister)
		}
	}
	updated := auths[1].Clone()
	updated.Metadata["secret"] = "manager-overwrite"
	if result, errUpdate := manager.Update(context.Background(), updated); errUpdate != nil || result == nil {
		t.Fatalf("Manager.Update(virtual) result=%#v err=%v", result, errUpdate)
	}
	current, errRead = os.ReadFile(path)
	if errRead != nil || string(current) != string(original) {
		t.Fatalf("source changed after manager virtual update: %s err=%v", current, errRead)
	}
}
