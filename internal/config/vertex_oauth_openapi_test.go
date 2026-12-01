package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestVertexOAuthOpenAPISaveAndReset(t *testing.T) {
	const source = `oauth-model-alias:
  Vertex:
    - {name: one, alias: alias-one, fork: true, force-mapping: true, openapi: true}
    - {name: two, alias: alias-two, openapi: false}
    - {name: three, alias: alias-three}
oauth-settings:
  Vertex:
    - {name: one, openapi: true}
    - {name: two, max-context-length: 65536, openapi: false}
    - {name: three}
`
	cfg, err := ParseConfigBytes([]byte(source))
	if err != nil {
		t.Fatal(err)
	}
	aliases, settings := cfg.OAuthModelAlias["vertex"], cfg.OAuthSettings["vertex"]
	want := []*bool{new(true), new(false), nil}
	if len(aliases) != len(want) || len(settings) != len(want) {
		t.Fatalf("sanitized config lost rules: %+v, %+v", aliases, settings)
	}
	for i, flag := range want {
		if !reflect.DeepEqual(aliases[i].OpenAPI, flag) || !reflect.DeepEqual(settings[i].OpenAPI, flag) {
			t.Fatalf("rule %d did not keep its OpenAPI value", i)
		}
	}
	cfg.SanitizeOAuthModelAlias()
	cfg.SanitizeOAuthSettings()
	*aliases[1].OpenAPI, *settings[1].OpenAPI = true, true
	if *cfg.OAuthModelAlias["vertex"][1].OpenAPI || *cfg.OAuthSettings["vertex"][1].OpenAPI {
		t.Fatal("sanitized configs shared an OpenAPI pointer with the input")
	}

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err = os.WriteFile(path, []byte(source), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, reset := range []bool{false, true} {
		if reset {
			cfg.OAuthModelAlias["vertex"][1].OpenAPI = nil
			cfg.OAuthSettings["vertex"][1].OpenAPI = nil
		}
		if err = SaveConfigPreserveComments(path, cfg); err != nil {
			t.Fatal(err)
		}
		loaded, err := LoadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(loaded.OAuthModelAlias, cfg.OAuthModelAlias) ||
			!reflect.DeepEqual(loaded.OAuthSettings, cfg.OAuthSettings) {
			t.Fatalf(
				"typed round trip changed OAuth rules (reset=%t): %+v, %+v", reset, loaded.OAuthModelAlias,
				loaded.OAuthSettings,
			)
		}
	}
}
