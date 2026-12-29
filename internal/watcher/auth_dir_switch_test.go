package watcher

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"gopkg.in/yaml.v3"
)

func cleanupTestWatcher(t *testing.T, watcher *Watcher) {
	t.Helper()
	t.Cleanup(
		func() {
			if errStop := watcher.Stop(); errStop != nil {
				t.Errorf("stop watcher: %v", errStop)
			}
		},
	)
}

func assertAuthDirChange(t *testing.T, watcher *Watcher, oldDir, newDir string) {
	t.Helper()
	watcher.clientsMutex.RLock()
	activeDir := watcher.authDir
	watcher.clientsMutex.RUnlock()
	if watcher.normalizeAuthPath(activeDir) != watcher.normalizeAuthPath(newDir) {
		t.Fatalf("active auth dir = %q, want %q", activeDir, newDir)
	}
	watched := make(map[string]bool)
	for _, path := range watcher.watcher.WatchList() {
		watched[watcher.normalizeAuthPath(path)] = true
	}
	if !watched[watcher.normalizeAuthPath(newDir)] {
		t.Fatalf("new auth directory is not watched: %#v", watcher.watcher.WatchList())
	}
	if watched[watcher.normalizeAuthPath(oldDir)] {
		t.Fatalf("old auth directory is still watched: %#v", watcher.watcher.WatchList())
	}
}

func prepareAuthDirChange(
	t *testing.T, oldDir, newDir string, reload func(*config.Config) bool,
) (*Watcher, *config.Config, string) {
	t.Helper()
	for _, dir := range []string{oldDir, newDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	configPath := filepath.Join(filepath.Dir(oldDir), "config.yaml")
	oldCfg := &config.Config{AuthDir: oldDir, Port: 8317}
	newCfg := &config.Config{AuthDir: newDir, Port: 8317}
	data, errMarshal := yaml.Marshal(newCfg)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	if errWrite := os.WriteFile(configPath, data, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	watcher, errNew := NewWatcher(configPath, oldDir, reload)
	if errNew != nil {
		t.Fatal(errNew)
	}
	cleanupTestWatcher(t, watcher)
	watcher.SetConfig(oldCfg)
	if errAdd := watcher.watcher.Add(filepath.Dir(configPath)); errAdd != nil {
		t.Fatal(errAdd)
	}
	if errAdd := watcher.watcher.Add(oldDir); errAdd != nil {
		t.Fatal(errAdd)
	}
	return watcher, newCfg, configDataHash(data)
}

func TestAcknowledgeConfigFileSwitchesAuthDirectoryWatch(t *testing.T) {
	root := t.TempDir()
	oldDir := filepath.Join(root, "old-auth")
	newDir := filepath.Join(root, "new-auth")
	watcher, newCfg, hash := prepareAuthDirChange(t, oldDir, newDir, nil)

	if !watcher.AcknowledgeConfigFile(newCfg, hash) {
		t.Fatal("AcknowledgeConfigFile() rejected committed config")
	}
	assertAuthDirChange(t, watcher, oldDir, newDir)
}

func TestReloadConfigPreparesAuthWatchBeforeRuntimeCallback(t *testing.T) {
	root := t.TempDir()
	oldDir := filepath.Join(root, "old-auth")
	newDir := filepath.Join(root, "new-auth")
	var watcher *Watcher
	watchPrepared := false
	watcher, _, _ = prepareAuthDirChange(t, oldDir, newDir,
		func(*config.Config) bool {
			for _, path := range watcher.watcher.WatchList() {
				if watcher.normalizeAuthPath(path) == watcher.normalizeAuthPath(newDir) {
					watchPrepared = true
				}
			}
			watcher.clientsMutex.RLock()
			defer watcher.clientsMutex.RUnlock()
			if watcher.normalizeAuthPath(watcher.authDir) != watcher.normalizeAuthPath(oldDir) {
				t.Fatal("watcher published new auth directory before runtime callback")
			}
			return true
		},
	)

	watcher.reloadConfigIfChanged()
	if !watchPrepared {
		t.Fatal("runtime callback ran before the new auth directory watch was prepared")
	}
}

func TestReloadConfigSwitchesAuthDirectoryWatch(t *testing.T) {
	root := t.TempDir()
	oldDir := filepath.Join(root, "old-auth")
	newDir := filepath.Join(root, "new-auth")
	watcher, _, _ := prepareAuthDirChange(t, oldDir, newDir, func(*config.Config) bool { return true })

	watcher.reloadConfigIfChanged()
	assertAuthDirChange(t, watcher, oldDir, newDir)
}
