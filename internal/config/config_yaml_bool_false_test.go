package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSaveConfigKeepsExplicitVertexOpenAPIFalse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("port: 8317\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		VertexCompatAPIKey: []VertexCompatKey{
			{APIKey: "vertex-fixture-a", OpenAPI: new(false)},
			{
				APIKey: "vertex-fixture-b", OpenAPI: new(true), Models: []VertexCompatModel{
					{Name: "fixture-model", OpenAPI: new(false)},
				},
			},
		},
	}
	if err := SaveConfigPreserveComments(path, cfg); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadConfigOptional(path, false)
	if err != nil {
		t.Fatal(err)
	}
	keys := loaded.VertexCompatAPIKey
	if len(keys) != 2 || keys[0].OpenAPI == nil || *keys[0].OpenAPI ||
		keys[1].OpenAPI == nil || !*keys[1].OpenAPI || len(keys[1].Models) != 1 ||
		keys[1].Models[0].OpenAPI == nil || *keys[1].Models[0].OpenAPI {
		t.Fatalf("saved Vertex OpenAPI overrides = %#v", keys)
	}
}
