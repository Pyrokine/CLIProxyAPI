package store

import (
	"path/filepath"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/xai"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestXAICredentialPathSelectionUsesStorePrecedence(t *testing.T) {
	dir := t.TempDir()
	name := xai.CredentialFileName("synthetic-subject")
	explicit := filepath.Join(dir, "selected-xai.json")
	for backend, resolve := range map[string]func(*coreauth.Auth) (string, error){
		"git":      (&GitTokenStore{baseDir: dir}).resolveAuthPath,
		"object":   (&ObjectTokenStore{authDir: dir}).resolveAuthPath,
		"postgres": (&PostgresStore{authDir: dir}).resolveAuthPath,
	} {
		t.Run(
			backend, func(t *testing.T) {
				record := &coreauth.Auth{Provider: "xai", ID: "previous.json", FileName: name}
				if path, err := resolve(record); err != nil || path != filepath.Join(dir, name) {
					t.Fatalf("FileName did not take precedence over ID: %q %v", path, err)
				}
				record.Attributes = map[string]string{coreauth.AttributePath: explicit}
				if path, err := resolve(record); err != nil || path != explicit {
					t.Fatalf("selected file did not take precedence over the generated filename: %q %v", path, err)
				}
				record.Attributes, record.FileName = nil, ""
				if path, err := resolve(record); err != nil || path != filepath.Join(dir, record.ID) {
					t.Fatalf("ID-only lookup selected the wrong path: %q %v", path, err)
				}
			},
		)
	}
}
