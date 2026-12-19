package management

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	sdkauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

func TestCredentialPrefixMatchesFileReload(t *testing.T) {
	for _, plugin := range []bool{false, true} {
		dir := t.TempDir()
		store := sdkauth.NewFileTokenStore()
		store.SetBaseDir(dir)
		manager := coreauth.NewManager(store, nil, nil)
		h := &Handler{authManager: manager, tokenStore: store, cfg: &config.Config{AuthDir: dir}}
		path := filepath.Join(dir, "sample.json")
		ctx := t.Context()
		want := ""
		if plugin {
			host := &uploadedPluginHost{}
			host.parse = func(_ context.Context, r pluginapi.AuthParseRequest) (*coreauth.Auth, bool, error) {
				return &coreauth.Auth{
					ID: r.FileName, FileName: r.FileName, Provider: "sample",
					Metadata: map[string]any{"type": "sample"},
				}, true, nil
			}
			h.pluginHost = host
			ctx = sdkauth.WithPluginAuthParser(ctx, host)
			want = "team/project"
		}
		data := []byte(`{"type":"sample","auth_kind":"oauth","plugin_owned":true,"note":"retain"}`)
		if err := h.saveUploadedAuth(ctx, dir, path, data); err != nil {
			t.Fatal(err)
		}
		resp := runConfigListRequest(
			h.PatchAuthFileFields, http.MethodPatch, "/auth-files/fields",
			`{"name":"sample.json","prefix":"/team/project/"}`,
		)
		if resp.Code != http.StatusOK {
			t.Fatalf("patch returned %d: %s", resp.Code, resp.Body.String())
		}
		current, ok := manager.GetByID("sample.json")
		loaded, err := store.List(ctx)
		if err != nil || !ok || len(loaded) != 1 || loaded[0].Prefix != want || current.Prefix != want ||
			coreauth.IsPluginVirtualAuth(current) || loaded[0].Metadata["note"] != "retain" {
			t.Fatalf("prefix did not survive reload: plugin=%t error=%v", plugin, err)
		}
	}
}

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
	for _, raw := range []string{
		`"model_aliases":[{"name":"model","alias":"invalid","force-mapping":"true"}]`,
		`"model-aliases":[{"name":"model","alias":"one"},{"name":"bad","alias":"two","fork":1}]`,
		`"model_aliases":[null]`,
	} {
		resp := runConfigListRequest(
			h.PatchAuthFileFields, http.MethodPatch, "/auth-files/fields",
			`{"name":"`+name+`",`+raw+`}`,
		)
		if resp.Code != http.StatusBadRequest {
			t.Fatalf("malformed aliases returned %d", resp.Code)
		}
	}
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
