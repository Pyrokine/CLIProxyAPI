package synthesizer

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/pluginapi"
)

func TestFileAuthKindControlsExclusions(t *testing.T) {
	ctx := &SynthesisContext{Config: &config.Config{}, AuthDir: t.TempDir(), Now: time.Now()}
	ctx.Config.OAuthExcludedModels = map[string][]string{"gemini-cli": {"global"}, "plugin": {"global"}}
	path := filepath.Join(ctx.AuthDir, "sample.json")
	entries, err := SynthesizeAuthFile(
		ctx, path, []byte(`{
		"type":"gemini", "project_id":"a,b", "auth_kind":"api-key", "excluded_models":["local"]
	}`),
	)
	if err != nil || len(entries) != 3 {
		t.Fatalf("Gemini identities: got %d, err=%v", len(entries), err)
	}
	for _, entry := range entries {
		if entry.AuthKind() != coreauth.AuthKindAPIKey || entry.Attributes["excluded_models"] != "local" {
			t.Errorf("identity %s did not inherit API key exclusions", entry.ID)
		}
	}
	ctx.PluginAuthParser = multiAuthParserFunc(
		func(context.Context, pluginapi.AuthParseRequest) (
			[]*coreauth.Auth, bool, error,
		) {
			return []*coreauth.Auth{
				{ID: "a", Provider: "plugin"},
				{ID: "b", Provider: "plugin", Attributes: map[string]string{"auth_kind": "oauth2"}, Prefix: "own"},
				{ID: "c", Provider: "plugin", Attributes: map[string]string{"auth_kind": "setup_token"}},
			}, true, nil
		},
	)
	entries, err = SynthesizeAuthFile(
		ctx, path, []byte(`{
		"type":"plugin", "auth_kind":"api_key", "prefix":"/team/project/", "excluded_models":["local"]
	}`),
	)
	if err != nil || len(entries) != 3 {
		t.Fatalf("plugin identities: got %d, err=%v", len(entries), err)
	}
	if entries[0].AuthKind() != coreauth.AuthKindAPIKey || entries[0].Attributes["excluded_models"] != "local" ||
		entries[0].Prefix != "team/project" || entries[1].AuthKind() != coreauth.AuthKindOAuth ||
		entries[1].Attributes["excluded_models"] != "global,local" || entries[1].Prefix != "own" ||
		entries[2].Attributes["auth_kind"] != "setup_token" {
		t.Fatal("file defaults replaced explicit plugin routing or classification")
	}
}
