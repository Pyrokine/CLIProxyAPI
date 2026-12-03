package config

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestConfigFileRejectsSameBytesFromAnotherFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fixture.yaml")
	original := []byte("port: 8317\n")
	first, err := WriteConfigFile(path, original, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := WriteConfigFile(path, original, &first); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteConfigFile(path, []byte("port: 8319\n"), &first); !errors.Is(err, ErrConfigFileChanged) {
		t.Fatalf("stale commit: %v", err)
	}
	if err := RemoveConfigFile(path, first); !errors.Is(err, ErrConfigFileChanged) {
		t.Fatalf("stale rollback removed a new file: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, original) {
		t.Fatalf("rejected rollback changed current file: %v", err)
	}
}

func TestConfigFileDirectorySyncFailureReturnsPublishedSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fixture.yaml")
	base, err := WriteConfigFile(path, []byte("port: 8317\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	candidate := []byte("port: 8318\n")
	syncFailure := errors.New("synthetic directory sync failure")
	written, err := writeConfigFile(
		path, candidate, &base, func(_ string) error {
			if current, err := os.ReadFile(path); err != nil || !bytes.Equal(current, candidate) {
				t.Fatalf("sync preceded replacement: current=%q err=%v", current, err)
			}
			return syncFailure
		},
	)
	if !errors.Is(err, ErrConfigDirectorySync) || !errors.Is(err, syncFailure) || !written.Exists() ||
		!bytes.Equal(written.Data, candidate) {
		t.Fatalf("published=%t data=%q err=%v", written.Exists(), written.Data, err)
	}
	if err = written.Check(path); err != nil {
		t.Fatalf("written snapshot no longer identifies the replacement: %v", err)
	}
	if rejected, err := WriteConfigFile(path, []byte("port: 8319\n"), &base); !errors.Is(err, ErrConfigFileChanged) ||
		rejected.Exists() {
		t.Fatalf("stale writer: published=%t err=%v", rejected.Exists(), err)
	}
}

func TestConfigFileSerializesCompetingProcesses(t *testing.T) {
	const value = "port: 8318\n"
	if path := os.Getenv("SYNTHETIC_CONFIG_FILE"); path != "" {
		base, err := ReadConfigFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := WriteConfigFile(path, []byte(value), &base); err != nil {
			if errors.Is(err, ErrConfigFileChanged) {
				t.Log("conflict")
				return
			}
			t.Fatal(err)
		}
		t.Log("committed")
		return
	}
	path := filepath.Join(t.TempDir(), "fixture.yaml")
	base, err := WriteConfigFile(path, []byte("port: 8317\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := acquireConfigWriteLock(base.target)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if unlock != nil {
			unlock()
		}
	}()
	type processResult struct {
		out []byte
		err error
	}
	results := make(chan processResult, 2)
	for range 2 {
		go func() {
			cmd := exec.CommandContext(
				t.Context(), os.Args[0], "-test.run=^TestConfigFileSerializesCompetingProcesses$", "-test.v",
			)
			cmd.Env = append(os.Environ(), "SYNTHETIC_CONFIG_FILE="+path)
			body, err := cmd.CombinedOutput()
			results <- processResult{body, err}
		}()
	}
	// Both children stage a candidate before the sidecar becomes available.
	waitForStagedConfigWriters(t, path)
	unlock()
	unlock = nil
	commits, conflicts := 0, 0
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Fatalf("child config writer: %v: %s", result.err, result.out)
		}
		commits += strings.Count(string(result.out), "committed")
		conflicts += strings.Count(string(result.out), "conflict")
	}
	if commits != 1 || conflicts != 1 {
		t.Fatalf("commits=%d, conflicts=%d", commits, conflicts)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != value {
		t.Fatalf("wrong committed config: %v", err)
	}
}

func waitForStagedConfigWriters(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		candidates, err := filepath.Glob(filepath.Join(filepath.Dir(path), ".cpa-config-tmp-*"))
		if err != nil {
			t.Fatal(err)
		}
		if len(candidates) == 2 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("competing config writers did not stage candidates")
}
