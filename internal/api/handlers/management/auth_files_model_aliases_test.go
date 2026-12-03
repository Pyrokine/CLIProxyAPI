package management

import (
	"net/http"
	"path/filepath"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	sdkauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestAuthFileClearingAliasRestoresParserDefaultImmediately(t *testing.T) {
	dir := t.TempDir()
	store := sdkauth.NewFileTokenStore()
	store.SetBaseDir(dir)
	manager := coreauth.NewManager(store, nil, nil)
	const name = "plugin-fixture.json"
	credential := &coreauth.Auth{
		ID: name, FileName: name, Provider: "codex", Status: coreauth.StatusActive,
		Attributes: map[string]string{"path": filepath.Join(dir, name)},
		Metadata:   map[string]any{"type": "codex"},
	}
	if err := coreauth.SetOAuthModelAliasesAttribute(
		credential, []config.OAuthModelAlias{
			{Name: "model", Alias: "plugin-default"},
		},
	); err != nil {
		t.Fatal(err)
	}
	coreauth.SavePluginOAuthModelAliasDefaults(credential)
	if _, err := manager.Register(t.Context(), credential); err != nil {
		t.Fatal(err)
	}
	h := &Handler{authManager: manager}
	for _, tc := range []struct{ aliases, want string }{
		{`[{"name":"model","alias":"operator-override"}]`, "operator-override"},
		{"null", "plugin-default"},
	} {
		resp := runConfigListRequest(
			h.PatchAuthFileFields,
			http.MethodPatch,
			"/auth-files/fields",
			`{"name":"`+name+`","model_aliases":`+tc.aliases+`}`,
		)
		if resp.Code != http.StatusOK {
			t.Fatalf("patch failed: %d %s", resp.Code, resp.Body.String())
		}
		current, ok := manager.GetByID(name)
		if !ok {
			t.Fatal("patched credential missing")
		}
		aliases := coreauth.OAuthModelAliasesFromAttributes(current.Attributes)
		if len(aliases) != 1 || aliases[0].Alias != tc.want {
			t.Fatalf("aliases = %+v, want %q", aliases, tc.want)
		}
		if tc.aliases == "null" {
			if _, exists := current.Metadata["model_aliases"]; exists {
				t.Fatal("parser default was persisted as an operator override")
			}
		}
	}
}
