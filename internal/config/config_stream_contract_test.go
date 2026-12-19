package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestConfigYAMLStreamEncodingAndRawEdits(t *testing.T) {
	text := []byte("# 中文 😀\r\nport: 8317\rhost: '127.0.0.1'\n...\r\n# archive\r---\r\nport: 8318\r\n")
	for _, prefix := range [][]byte{nil, []byte(configUTF8BOM), {0xff, 0xfe}, {0xfe, 0xff}} {
		input := PreserveConfigYAMLBOM(prefix, text)
		cfg, err := ParseConfigBytes(input)
		if err != nil || cfg.Port != 8317 {
			t.Fatalf("parse %x: cfg=%v error=%v", prefix, cfg != nil, err)
		}
		documents, err := DecodeConfigYAMLDocuments(input)
		if err != nil || len(documents) != 2 {
			t.Fatalf("decode stream: %v", err)
		}
		getOrCreateMapValue(documents[0].Content[0], "port").Value = "8319"
		got, err := RewriteConfigYAML(input, documents[0])
		want := PreserveConfigYAMLBOM(prefix, bytes.Replace(text, []byte("port: 8317"), []byte("port: 8319"), 1))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("raw edit %x changed unrelated bytes: %v\ngot: %q\nwant: %q", prefix, err, got, want)
		}
		path := filepath.Join(t.TempDir(), "fixture.yaml")
		if err := os.WriteFile(path, got, 0o600); err != nil {
			t.Fatal(err)
		}
		loaded, err := LoadConfig(path)
		if err != nil || loaded.Port != 8319 {
			t.Fatalf("load encoded stream: %v", err)
		}
		if err := SaveConfigPreserveCommentsUpdateNestedScalar(path, []string{"host"}, "127.0.0.2"); err != nil {
			t.Fatal(err)
		}
		written, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		decoded, err := YAMLText(written)
		if err != nil || !bytes.HasSuffix(decoded, []byte("...\r\n# archive\r---\r\nport: 8318\r\n")) {
			t.Fatalf("archive changed: %v", err)
		}
	}
}

func TestConfigYAMLRejectsInvalidEncodingAndTrailingSyntax(t *testing.T) {
	for _, input := range [][]byte{
		{0xff, 0xfe, 1}, {0xff, 0xfe, 0x00, 0xd8}, {0xfe, 0xff, 0xdc, 0x00},
		[]byte("port: 8317\r---\rinvalid: [\r"), []byte("host: \x00\n"),
	} {
		if _, err := ParseConfigBytes(input); err == nil {
			t.Fatalf("accepted %q", input)
		}
	}
}

func TestConfigYAMLScalarEditsPreserveOtherFields(t *testing.T) {
	for _, scalar := range []string{
		"plain", "'single '' quote'", `"double \" quote"`, "!!str '001'", "!!int 123", "!fixture 'custom'",
		"!<tag:example.invalid,2026:fixture> 'custom'",
		"|- # note\n  line one\n  line two", ">\n  folded one\n  folded two", "line one\n  continued two", "",
		"plain,comma]",
		"line one\n" + strings.Repeat("  continued part\n", 1000),
	} {
		input := []byte("value: " + scalar + "\nport: 8317\r\n...\r\n---\narchived: true\r")
		if scalar == "" {
			input = []byte("value:\nport: 8317\r\n...\r\n---\narchived: true\r")
		}
		documents, err := DecodeConfigYAMLDocuments(input)
		if err != nil {
			t.Fatalf("fixture %q: %v", scalar, err)
		}
		value := getOrCreateMapValue(documents[0].Content[0], "value")
		original := *value
		value.Value, value.Tag = "replacement", "!!str"
		got, err := RewriteConfigYAML(input, documents[0])
		if err != nil || !bytes.HasSuffix(got, []byte("port: 8317\r\n...\r\n---\narchived: true\r")) {
			t.Fatalf("scalar %q: %v\n%s", scalar, err, got)
		}
		restoredDocuments, err := DecodeConfigYAMLDocuments(got)
		if err != nil {
			t.Fatal(err)
		}
		restoredValue := getOrCreateMapValue(restoredDocuments[0].Content[0], "value")
		restoredValue.Value, restoredValue.Tag, restoredValue.Style = original.Value, original.Tag, original.Style
		if _, err := RewriteConfigYAML(got, restoredDocuments[0]); err != nil {
			t.Fatalf("restore scalar %q: %v", scalar, err)
		}
	}
}

func TestConfigYAMLBlockScalarAtEndOfFile(t *testing.T) {
	for _, scalar := range []string{
		"|\n  first line\n    indented line\n  last line\n", "|+\n  value\n\n\n", "|-\n  value",
		">\n  first line\n  second line\n",
	} {
		input := []byte("value: " + scalar)
		documents, err := DecodeConfigYAMLDocuments(input)
		if err != nil {
			t.Fatal(err)
		}
		value := getOrCreateMapValue(documents[0].Content[0], "value")
		original := *value
		value.Value = "placeholder"
		redacted, err := RewriteConfigYAML(input, documents[0])
		if err != nil {
			t.Fatalf("redact EOF scalar %q: %v", scalar, err)
		}
		documents, err = DecodeConfigYAMLDocuments(redacted)
		if err != nil {
			t.Fatal(err)
		}
		value = getOrCreateMapValue(documents[0].Content[0], "value")
		value.Value, value.Tag, value.Style = original.Value, original.Tag, original.Style
		sourceDocuments, err := DecodeConfigYAMLDocuments(input)
		if err != nil {
			t.Fatal(err)
		}
		sourceValue := getOrCreateMapValue(sourceDocuments[0].Content[0], "value")
		restored, err := RewriteConfigYAMLDocuments(
			redacted, documents, YAMLScalarSource{
				Data: input, Root: sourceDocuments[0], Nodes: map[*yaml.Node]*yaml.Node{value: sourceValue},
			},
		)
		if err != nil || !bytes.Equal(restored, input) {
			t.Fatalf("restore EOF scalar %q: %v\ngot=%q", scalar, err, restored)
		}
	}
}

func TestConfigYAMLRoutingMigrationPreservesRawSurroundings(t *testing.T) {
	for _, routing := range []string{
		"routing:\r\n  # routing settings\r\n  session-affinity: true\r\n  claude-code-session-affinity: false\r\n",
		"routing: {claude-code-session-affinity: false, session-affinity: true} # same-line comment\r\n",
		"routing: *defaults\r\n",
		"routing: &local\r\n  claude-code-session-affinity: false\r\n  session-affinity: true\r\n",
	} {
		prefix := "# 中文 😀\r\nport: 8317\r" +
			"defaults: &defaults {claude-code-session-affinity: false, session-affinity: true}\n"
		suffix := "host: '127.0.0.1'\r...\r\n# archive\r---\r\nport: 8318\r\n"
		for _, bom := range [][]byte{nil, {0xef, 0xbb, 0xbf}, {0xff, 0xfe}, {0xfe, 0xff}} {
			input := PreserveConfigYAMLBOM(bom, []byte(prefix+routing+suffix))
			migrated, err := MigrateRoutingSessionAffinityYAML(input)
			if err != nil {
				t.Fatalf("migrate %q: %v", routing, err)
			}
			text, err := YAMLText(migrated)
			if err != nil || !bytes.HasPrefix(text, []byte(prefix)) || !bytes.HasSuffix(text, []byte(suffix)) {
				t.Fatalf("migration rewrote unrelated bytes: %v\n%s", err, text)
			}
			cfg, err := ParseConfigBytes(migrated)
			if err != nil || !cfg.Routing.SessionAffinity {
				t.Fatalf("migrated routing policy: %v", err)
			}
		}
	}
}

func TestConfigYAMLEmptyCollectionEditsPreserveFollowingFields(t *testing.T) {
	for _, collection := range []string{
		"items:\r\n- alpha\r\n- beta\r\n", "items:\r\n  - alpha\r\n", "items: [alpha, beta]\r\n",
		"items:\r\n  previous: value\r\n",
	} {
		suffix := "next: 'value'\r...\r\n---\rarchived: true\n"
		input := []byte(collection + suffix)
		documents, err := DecodeConfigYAMLDocuments(input)
		if err != nil {
			t.Fatal(err)
		}
		getOrCreateMapValue(documents[0].Content[0], "items").Content = nil
		updated, err := RewriteConfigYAML(input, documents[0])
		if err != nil || !bytes.HasSuffix(updated, []byte(suffix)) || bytes.Contains(
			updated, []byte("alpha"),
		) || bytes.Contains(updated, []byte("previous")) {
			t.Fatalf("empty collection %q: %v\n%s", collection, err, updated)
		}
	}
}

func TestAdoptedConfigFieldsRoundTrip(t *testing.T) {
	body := []byte("claude:\n  cloak-cache-ttl: ' 5M '\n" +
		"claude-api-key:\n  - api-key: fixture\n    cloak:\n      cache-ttl: ' 1H '\n" +
		"devin:\n  model-level-cooling: true\n" +
		"routing:\n  session-affinity-rebind-on-models: ['001', 'gpt-*', '001']\n" +
		"models-catalog-source: /tmp/fixture-models.json\n" +
		"codex-models-catalog-source: https://8.8.8.8/codex.json\n")
	cfg, err := ParseConfigBytes(body)
	if err != nil {
		t.Fatal(err)
	}
	cloned, err := Clone(cfg)
	if err != nil || cloned.Claude.CloakCacheTTL != "5m" || cloned.ClaudeKey[0].Cloak.CacheTTL != "1h" ||
		!cloned.Devin.ModelLevelCooling || len(cloned.Routing.SessionAffinityRebindOnModels) != 3 {
		t.Fatalf("configuration not propagated: %v", err)
	}
	path := filepath.Join(t.TempDir(), "fixture.yaml")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := SaveConfigPreserveComments(path, cloned); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadConfig(path)
	if err != nil || loaded.Claude.CloakCacheTTL != "5m" || loaded.ClaudeKey[0].Cloak.CacheTTL != "1h" ||
		loaded.ModelsCatalogSource != "/tmp/fixture-models.json" {
		t.Fatalf("saved config lost fields: %v", err)
	}
	loaded.ModelsCatalogSource, loaded.CodexModelsCatalogSource, loaded.DevinModelsCatalogSource = "", "", ""
	loaded.Claude.CloakCacheTTL, loaded.ClaudeKey[0].Cloak.CacheTTL = "", ""
	loaded.Routing.SessionAffinityRebindOnModels = nil
	loaded.Devin.ModelLevelCooling = false
	if err := SaveConfigPreserveComments(path, loaded); err != nil {
		t.Fatal(err)
	}
	cleared, err := LoadConfig(path)
	if err != nil || cleared.ModelsCatalogSource != "" || cleared.CodexModelsCatalogSource != "" ||
		cleared.DevinModelsCatalogSource != "" || cleared.Claude.CloakCacheTTL != "" ||
		len(cleared.Routing.SessionAffinityRebindOnModels) != 0 || cleared.Devin.ModelLevelCooling {
		t.Fatalf("cleared config fields were restored from old YAML: %v", err)
	}
	if cloak := cleared.ClaudeKey[0].Cloak; cloak != nil && cloak.CacheTTL != "" {
		t.Fatal("per-key TTL did not return to inheritance")
	}
	for _, bad := range []string{
		"claude:\n  cloak-cache-ttl: 30m\n",
		"claude-api-key:\n  - api-key: fixture\n    cloak:\n      cache-ttl: forever\n",
		"models-catalog-source: relative.json\n", "devin-models-catalog-source: ftp://example.invalid/a\n",
	} {
		if _, err := ParseConfigBytes([]byte(bad)); err == nil {
			t.Fatalf("accepted %q", bad)
		}
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadConfig(path); err == nil {
			t.Fatalf("loaded invalid %q", bad)
		}
	}
	defaults, err := ParseConfigBytes([]byte("port: 8317\n"))
	if err != nil || defaults.Claude.CloakCacheTTL != "" || defaults.Devin.ModelLevelCooling ||
		len(defaults.Routing.SessionAffinityRebindOnModels) != 0 {
		t.Fatalf("defaults changed: %v", err)
	}
}
