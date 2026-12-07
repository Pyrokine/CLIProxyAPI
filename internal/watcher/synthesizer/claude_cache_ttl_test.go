package synthesizer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
)

func TestClaudeOAuthCacheTTLFileReloadAndValidation(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "claude.json")
	ctx := &SynthesisContext{AuthDir: dir, Config: &config.Config{}, Now: time.Now(), StrictFileParsing: true}
	var identity string
	for _, step := range []struct {
		value any
		want  string
		valid bool
	}{
		{" 5M ", "5m", true}, {" 1H ", "1h", true}, {"", "", true}, {"30m", "", false}, {true, "", false},
		{nil, "", false},
	} {
		raw, err := json.Marshal(
			map[string]any{
				"type": "claude", "access_token": "synthetic-credential", "cloak_cache_ttl": step.value,
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		auths, err := SynthesizeAuthFile(ctx, path, raw)
		if step.valid {
			if err != nil || len(auths) != 1 || auths[0].Metadata["cloak_cache_ttl"] != step.want {
				t.Fatalf("file TTL=%v: auth=%v error=%v", step.value, len(auths), err)
			}
			if identity == "" {
				identity = auths[0].ID
			} else if identity != auths[0].ID {
				t.Fatal("cache TTL changed the file credential identity")
			}
		} else if err == nil || !strings.Contains(err.Error(), "cloak_cache_ttl") || strings.Contains(
			err.Error(), "synthetic-credential",
		) {
			t.Fatalf("invalid file TTL was not reported safely: %v", err)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		scanned, incomplete := NewFileSynthesizer().Scan(ctx)
		if step.valid {
			if incomplete != nil || len(scanned) != 1 || scanned[0].Metadata["cloak_cache_ttl"] != step.want {
				t.Fatalf("scan lost normalized TTL: %v", incomplete)
			}
		} else {
			if incomplete == nil {
				t.Fatal("scan hid an invalid TTL")
			}
			if _, exists := incomplete.Paths[path]; !exists {
				t.Fatalf("scan did not identify invalid path: %v", incomplete)
			}
		}
	}
}
