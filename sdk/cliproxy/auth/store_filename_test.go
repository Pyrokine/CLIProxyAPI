package auth

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func writeFilenameCredential(t *testing.T, path, payload string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAuthJSONDeletePaths(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"7", "step-4dfe33e3", "team/account", "mixed.JSON"} {
		want := name + ".json"
		if name == "mixed.JSON" {
			want = name
		}
		if got := EnsureAuthJSONFileName(name); got != want {
			t.Fatalf("name %q = %q, want %q", name, got, want)
		}
	}
	exact := filepath.Join(dir, "account")
	canonical := exact + ".json"
	writeFilenameCredential(t, canonical, `{}`)
	if got, err := ExistingAuthDeletePath("account", dir); err != nil || got != canonical {
		t.Fatalf("canonical fallback = %q, %v", got, err)
	}
	writeFilenameCredential(t, exact, `{}`)
	if got, err := ExistingAuthDeletePath("account", dir); err != nil || got != exact {
		t.Fatalf("exact priority = %q, %v", got, err)
	}
	if err := os.Remove(exact); err != nil {
		t.Fatal(err)
	}
	if got, err := VersionedAuthDeletePath(exact, dir, PersistedVersion{Path: exact}); err != nil || got != exact {
		t.Fatalf("versioned absent legacy = %q, %v", got, err)
	}
	if _, _, err := ResolveDeleteAuthPath("../escape", dir); err == nil {
		t.Fatal("relative traversal accepted")
	}
}

func TestNormalizePluginPersistFileNameIdentity(t *testing.T) {
	dir := t.TempDir()
	writeFilenameCredential(
		t, filepath.Join(dir, "provider-7.json"),
		`{"type":"provider","account_id":9007199254740993,"email":"USER@example.invalid",`+
			`"note":"canonical","access_token":"old"}`,
	)
	writeFilenameCredential(t, filepath.Join(dir, "other.json"), `{"type":"other","account_id":9007199254740993}`)
	record := &Auth{
		ID: "7", Provider: "provider", Metadata: map[string]any{
			"account_id": json.Number("9007199254740993"), "email": "user@example.invalid", "access_token": "new",
		},
	}
	if err := NormalizePluginPersistFileName(dir, record); err != nil {
		t.Fatal(err)
	}
	if record.ID != "7" || record.FileName != "provider-7.json" ||
		record.Metadata["note"] != "canonical" || record.Metadata["access_token"] != "new" {
		t.Fatalf("canonical identity/settings = %#v", record)
	}
	conflict := &Auth{
		ID: "7", Provider: "provider", FileName: "provider-7",
		Metadata: map[string]any{"account_id": json.Number("9007199254740992")},
	}
	if err := NormalizePluginPersistFileName(dir, conflict); err == nil {
		t.Fatal("adjacent large integer account conflict accepted")
	}
	for _, id := range []string{"../escape", filepath.Join(t.TempDir(), "absolute")} {
		invalid := &Auth{
			ID: id, Provider: "provider", Metadata: map[string]any{"account_id": json.Number("9007199254740993")},
		}
		if err := NormalizePluginPersistFileName(dir, invalid); err == nil {
			t.Fatalf("invalid plugin ID %q reused a canonical credential", id)
		}
	}
	writeFilenameCredential(
		t, filepath.Join(dir, "duplicate.json"),
		`{"type":"provider","account_id":9007199254740993,"email":"user@example.invalid"}`,
	)
	ambiguous := &Auth{
		ID: "7", Provider: "provider", Metadata: map[string]any{"account_id": json.Number("9007199254740993")},
	}
	if err := NormalizePluginPersistFileName(dir, ambiguous); err == nil {
		t.Fatal("multiple account files accepted")
	}
}

func TestAuthFileMigrationRequiresMatchingLegacy(t *testing.T) {
	for _, test := range []struct {
		name, legacy, canonicalAccount string
		migrates, fails                bool
	}{
		{"absent", "", "old-account", false, false},
		{"different-account", `{"type":"provider","account_id":"other-account"}`, "old-account", false, false},
		{"canonical-conflict", `{"type":"provider","account_id":"new-account"}`, "old-account", false, true},
		{
			"matching", `{"type":"provider","account_id":"new-account","note":"legacy","prefix":"team"}`, "new-account",
			true, false,
		},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "chosen.json")
				writeFilenameCredential(
					t, path,
					`{"type":"provider","account_id":"`+test.canonicalAccount+
						`","note":"canonical","cloak_cache_ttl":"1h"}`,
				)
				if test.legacy != "" {
					writeFilenameCredential(t, filepath.Join(dir, "account"), test.legacy)
				}
				record := &Auth{
					ID: "account", Provider: "provider", Attributes: map[string]string{AttributePath: path},
					Metadata: map[string]any{
						"type": "provider", "account_id": "new-account", "access_token": "new-synthetic",
					},
				}
				migration, err := PrepareAuthFileMigration(record, path, dir, "")
				if (err != nil) != test.fails || (migration != nil) != test.migrates {
					t.Fatalf("migration = %#v, %v", migration, err)
				}
				if test.migrates {
					if record.Metadata["note"] != "canonical" || record.Metadata["prefix"] != "team" ||
						record.Metadata["access_token"] != "new-synthetic" {
						t.Fatalf("migration settings = %#v", record.Metadata)
					}
				} else if !test.fails {
					for _, field := range []string{"note", "cloak_cache_ttl"} {
						if _, exists := record.Metadata[field]; exists {
							t.Fatalf("migration without a matched legacy restored %s", field)
						}
					}
				}
			},
		)
	}
}

func TestAuthFileMigrationVerifiesAccountAndVersion(t *testing.T) {
	for _, test := range []struct {
		name, payload string
		matched       bool
	}{
		{"same", `{"type":"provider","account_id":"7","note":"legacy","access_token":"old"}`, true},
		{"different-provider", `{"type":"other","account_id":"7"}`, false},
		{"different-account", `{"type":"provider","account_id":"8"}`, false},
		{"unidentified", `{"type":"provider","note":"unrelated"}`, false},
		{"invalid", `unrelated`, false},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				dir := t.TempDir()
				path := filepath.Join(dir, "7")
				writeFilenameCredential(t, path, test.payload)
				record := &Auth{
					ID: "7", Provider: "provider", Metadata: map[string]any{"account_id": "7", "access_token": "new"},
				}
				migration, err := PrepareAuthFileMigration(record, path+".json", dir, "")
				if err != nil || (migration != nil) != test.matched {
					t.Fatalf("migration = %#v, %v", migration, err)
				}
				if migration != nil {
					if record.Metadata["note"] != "legacy" || record.Metadata["access_token"] != "new" {
						t.Fatalf("merged metadata = %#v", record.Metadata)
					}
					writeFilenameCredential(t, path, `{"type":"provider","account_id":"7","access_token":"concurrent"}`)
					if deleted, err := RemoveFileIfVersion(path, migration.Version); err != nil || deleted {
						t.Fatalf("concurrent legacy deletion = %v, %v", deleted, err)
					}
				}
			},
		)
	}
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside")
	writeFilenameCredential(t, outside, `{"type":"provider","account_id":"7"}`)
	if err := os.Symlink(outside, filepath.Join(dir, "7")); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareAuthFileMigration(
		&Auth{ID: "7", Provider: "provider"}, filepath.Join(dir, "7.json"), dir, "",
	); err == nil {
		t.Fatal("redirected legacy credential accepted")
	}
}
