package auth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTokenFileAtomicLongestName(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, strings.Repeat("a", 250)+".json")
	original := []byte(`{"access_token":"old"}`)
	if err := WriteTokenFileAtomic(path, original); err != nil {
		t.Fatal(err)
	}
	if err := PublishTokenFile(
		path, func(candidate string) error {
			if strings.Contains(filepath.Base(candidate), strings.Repeat("a", 32)) {
				t.Fatalf("temporary file includes the target basename: %q", candidate)
			}
			return os.WriteFile(candidate, []byte(`{"access_token":"new"}`), 0o600)
		},
	); err != nil {
		t.Fatal(err)
	}
	if err := WriteTokenFileAtomic(path, original); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil || string(raw) != string(original) {
		t.Fatalf("restored credential = %q, %v", raw, err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("credential mode = %v, %v", info, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(path) {
		t.Fatalf("temporary files remain: %v, %v", entries, err)
	}
}

func TestSaveTokenJSONFailurePreservesExistingCredential(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "token.json")
	original := []byte(`{"access_token":"old"}`)
	if errWrite := os.WriteFile(filePath, original, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	storage := struct {
		Unsupported chan int `json:"unsupported"`
	}{Unsupported: make(chan int)}
	if errSave := SaveTokenJSON(filePath, storage, nil); errSave == nil {
		t.Fatal("SaveTokenJSON() succeeded with unsupported value")
	}
	current, errRead := os.ReadFile(filePath)
	if errRead != nil {
		t.Fatal(errRead)
	}
	if string(current) != string(original) {
		t.Fatalf("credential changed after failed save: %q", current)
	}
}

func TestSaveTokenJSON_FilePermissions(t *testing.T) {
	dir := t.TempDir()
	filePath := filepath.Join(dir, "auth", "test-token.json")

	type tokenData struct {
		Token string `json:"token"`
	}
	storage := tokenData{Token: "secret-value"}
	metadata := map[string]any{"provider": "test"}

	if err := SaveTokenJSON(filePath, storage, metadata); err != nil {
		t.Fatalf("SaveTokenJSON failed: %v", err)
	}

	info, err := os.Stat(filePath)
	if err != nil {
		t.Fatalf("stat failed: %v", err)
	}

	perm := info.Mode().Perm()
	if perm != 0o600 {
		t.Fatalf("expected file permissions 0600, got %o", perm)
	}
}
