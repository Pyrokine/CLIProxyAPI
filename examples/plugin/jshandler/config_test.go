package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	legacyyaml "gopkg.in/yaml.v3"
)

func TestParseJSHandlerConfigFromHostYAML(t *testing.T) {
	var hostNode legacyyaml.Node
	if err := legacyyaml.Unmarshal(
		[]byte(`defaults: &defaults
  enabled: false
  timeout: 2s
  script_paths: [fixture.js]
<<: *defaults
priority: 0
opaque_int: 9223372036854775807
`), &hostNode,
	); err != nil {
		t.Fatal(err)
	}
	raw, errMarshal := legacyyaml.Marshal(&hostNode)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	cfg, errParse := parseJSHandlerConfig(raw)
	if errParse != nil {
		t.Fatal(errParse)
	}
	if cfg.Enabled || cfg.Timeout != 2*time.Second || len(cfg.ScriptPaths) != 1 || cfg.ScriptPaths[0] != "fixture.js" {
		t.Fatalf("host YAML configuration changed: %+v", cfg)
	}
}

func writeLinkedTestHandlerScript(t *testing.T, pluginDir, target string) {
	t.Helper()
	if err := os.WriteFile(target, []byte("function on_before_request(ctx) { return ctx; }\n"), 0600); err != nil {
		t.Fatalf("write handler script: %v", err)
	}
	if err := os.Symlink(target, filepath.Join(pluginDir, "handler.js")); err != nil {
		t.Skipf("os.Symlink() is not available: %v", err)
	}
}

func TestResolvedScriptPathsRejectsRelativeSymlinkEscapingPluginDir(t *testing.T) {
	pluginDir := t.TempDir()
	writeLinkedTestHandlerScript(t, pluginDir, filepath.Join(t.TempDir(), "handler.js"))

	cfg := jsHandlerConfig{ScriptPaths: []string{"handler.js"}}
	_, errResolve := cfg.resolvedScriptPaths(pluginDir)
	if errResolve == nil {
		t.Fatal("resolvedScriptPaths() expected error for escaping symlink")
	}
	if !strings.Contains(errResolve.Error(), "escapes plugin_dir") {
		t.Fatalf("resolvedScriptPaths() error = %v, want escapes plugin_dir", errResolve)
	}
}

func TestResolvedScriptPathsAllowsRelativeSymlinkInsidePluginDir(t *testing.T) {
	pluginDir := t.TempDir()
	scriptsDir := filepath.Join(pluginDir, "scripts")
	if errMkdir := os.Mkdir(scriptsDir, 0700); errMkdir != nil {
		t.Fatalf("os.Mkdir() error = %v", errMkdir)
	}
	realScript := filepath.Join(scriptsDir, "handler.js")
	writeLinkedTestHandlerScript(t, pluginDir, realScript)

	cfg := jsHandlerConfig{ScriptPaths: []string{"handler.js"}}
	paths, errResolve := cfg.resolvedScriptPaths(pluginDir)
	if errResolve != nil {
		t.Fatalf("resolvedScriptPaths() error = %v", errResolve)
	}
	if len(paths) != 1 {
		t.Fatalf("resolvedScriptPaths() returned %d paths, want 1", len(paths))
	}
	resolvedRealScript, errEval := filepath.EvalSymlinks(realScript)
	if errEval != nil {
		t.Fatalf("filepath.EvalSymlinks() error = %v", errEval)
	}
	if paths[0] != resolvedRealScript {
		t.Fatalf("resolvedScriptPaths()[0] = %q, want %q", paths[0], resolvedRealScript)
	}
}
