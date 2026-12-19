package management

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	sdkAuth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestPatchClaudeOAuthCacheTTL(t *testing.T) {
	for _, test := range []struct {
		name, provider, fields, want string
		status                       int
	}{
		{"five-minutes", "claude", `"cloak_cache_ttl":" 5M "`, "5m", http.StatusOK},
		{"one-hour", "claude", `"cloak_cache_ttl":"1H"`, "1h", http.StatusOK},
		{"inherit", "claude", `"cloak_cache_ttl":" "`, "", http.StatusOK},
		{"omitted", "claude", `"note":"updated"`, "1h", http.StatusOK},
		{"invalid", "claude", `"cloak_cache_ttl":"30m","note":"changed"`, "1h", http.StatusBadRequest},
		{"null", "claude", `"cloak_cache_ttl":null`, "1h", http.StatusBadRequest},
		{"boolean", "claude", `"cloak_cache_ttl":true`, "1h", http.StatusBadRequest},
		{"number", "claude", `"cloak_cache_ttl":5`, "1h", http.StatusBadRequest},
		{"other-provider", "codex", `"cloak_cache_ttl":"5m"`, "1h", http.StatusBadRequest},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				dir := t.TempDir()
				store := sdkAuth.NewFileTokenStore()
				store.SetBaseDir(dir)
				manager := coreauth.NewManager(store, nil, nil)
				const name = "credential.json"
				if _, err := manager.Register(
					t.Context(), &coreauth.Auth{
						ID: name, FileName: name, Provider: test.provider,
						Metadata: map[string]any{
							"type": test.provider, "refresh_token": "synthetic", "cloak_cache_ttl": "1h",
							"note": "original",
						},
					},
				); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(dir, name)
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: dir}, manager, withTokenStore(store))
				t.Cleanup(func() { _ = h.Close() })
				ctx, response := newArtifactCacheTestContext(
					http.MethodPatch, "/v0/management/auth-files/fields", `{"name":"credential.json",`+test.fields+`}`,
				)
				h.PatchAuthFileFields(ctx)
				if response.Code != test.status {
					t.Fatalf("PATCH status=%d body=%s", response.Code, response.Body)
				}
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var saved map[string]any
				if err := json.Unmarshal(raw, &saved); err != nil {
					t.Fatal(err)
				}
				current, exists := manager.GetByID(name)
				if !exists {
					t.Fatal("credential removed")
				}
				for _, metadata := range []map[string]any{saved, current.Metadata} {
					got, exists := metadata["cloak_cache_ttl"]
					if test.want == "" && exists || test.want != "" && got != test.want {
						t.Fatalf("cache TTL = %#v, want %q", got, test.want)
					}
				}
				if test.status != http.StatusOK &&
					(string(raw) != string(before) || current.Metadata["note"] != "original") {
					t.Fatal("rejected TTL changed credential settings")
				}
			},
		)
	}
}
