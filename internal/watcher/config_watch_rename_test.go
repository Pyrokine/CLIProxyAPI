package watcher

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
)

func TestConfigWatchTracksWritesAfterSymlinkReplacement(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires symlink privileges")
	}
	directory := t.TempDir()
	authDirectory := t.TempDir()
	targetDirectory := t.TempDir()
	configPath := filepath.Join(directory, "config.yaml")
	first := filepath.Join(targetDirectory, "one.yaml")
	second := filepath.Join(targetDirectory, "two.yaml")
	writeConfig := func(path string, port int) {
		t.Helper()
		if err := os.WriteFile(
			path, fmt.Appendf(
				nil, "port: %d\nauth-dir: %q\n", port,
				authDirectory,
			), 0o600,
		); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig(first, 8317)
	if err := os.Symlink(first, configPath); err != nil {
		t.Fatal(err)
	}
	ports := make(chan int, 4)
	w, err := NewWatcher(
		configPath, authDirectory, func(cfg *config.Config) bool {
			select {
			case ports <- cfg.Port:
			default:
			}
			return true
		},
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Stop() })
	w.SetConfig(&config.Config{Port: 8317, AuthDir: authDirectory})
	if err := w.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	waitForPort := func(port int) {
		t.Helper()
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		for {
			select {
			case got := <-ports:
				if got == port {
					return
				}
			case <-timer.C:
				t.Fatalf("configuration did not reload port %d", port)
			}
		}
	}
	writeConfig(first, 9317)
	waitForPort(9317)
	writeConfig(second, 9318)
	newLink := filepath.Join(directory, "replacement")
	if err := os.Symlink(second, newLink); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(newLink, configPath); err != nil {
		t.Fatal(err)
	}
	waitForPort(9318)
	writeConfig(second, 9319)
	waitForPort(9319)
}

func TestConfigWatchKeepsSharedDirectoryWhenAuthDirChanges(t *testing.T) {
	configDir, authDir := t.TempDir(), t.TempDir()
	t.Chdir(configDir)
	const configPath = "config.yaml"
	writeConfig := func(dir string) []byte {
		t.Helper()
		data := fmt.Appendf(nil, "port: 8317\nauth-dir: %q\n", dir)
		if err := os.WriteFile(configPath, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return data
	}
	writeConfig(authDir)
	w, err := NewWatcher(configPath, authDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Stop() })
	w.SetConfig(&config.Config{Port: 8317, AuthDir: authDir})
	if err := w.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{configDir, authDir, configDir, authDir} {
		data := writeConfig(dir)
		if !w.AcknowledgeConfigFile(&config.Config{Port: 8317, AuthDir: dir}, configDataHash(data)) {
			t.Fatalf("could not replace auth directory with %s", dir)
		}
		configWatches := 0
		for _, watched := range w.watcher.WatchList() {
			if w.normalizedFilePath(watched) == w.normalizedFilePath(configDir) {
				configWatches++
			}
		}
		if configWatches != 1 {
			t.Fatalf("config directory watches = %d after auth directory change; want 1", configWatches)
		}
	}
}
