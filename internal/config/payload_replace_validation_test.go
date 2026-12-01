package config

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestPayloadReplaceInvalidRegexIsolation(t *testing.T) {
	data := []byte(`port: 8317
payload:
  replace:
    - target: {role: user, all: true}
      replacements:
        - {pattern: '[fixture-invalid-', replacement: fixture-hidden}
        - {fixture: ''}
        - {pattern: 'valid \w+', replacement: accepted}
    - target: {role: system, all: true}
      replacements: [{pattern: '(', replacement: omitted}]
    - target: {paths: [messages.0.content]}
      replacements: [{unchanged: exact}]
`)
	var raw Config
	if err := yaml.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := LoadConfigOptional(path, false)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := ParseConfigBytes(data)
	if err != nil {
		t.Fatal(err)
	}
	for _, observed := range []*Config{loaded, parsed} {
		if !reflect.DeepEqual(observed.Payload.Replace, raw.Payload.Replace) {
			t.Fatal("loading must preserve the configured rules for diagnostics and later editing")
		}
		warnings := strings.Join(ValidateConfig(observed), "\n")
		if !strings.Contains(warnings, "payload.replace[0].replacements[0]") ||
			!strings.Contains(warnings, "payload.replace[1].replacements[0]") ||
			strings.Contains(warnings, "fixture-invalid") || strings.Contains(warnings, "fixture-hidden") {
			t.Fatalf("regex warnings must identify the invalid entries without their values: %q", warnings)
		}
	}
	file, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(file, data) {
		t.Fatalf("loading the configuration changed its stored bytes: %v", err)
	}
}
