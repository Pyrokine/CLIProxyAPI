package store

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
)

func TestConfigMirrorWaitsForManagementLock(t *testing.T) {
	const original = "port: 8317\n"
	const management = "port: 8318\n"
	const remote = "port: 8319\n"
	if path := os.Getenv("SYNTHETIC_CONFIG_MIRROR_PATH"); path != "" {
		base, err := config.ReadConfigFile(path)
		if err != nil {
			t.Fatal(err)
		}
		release, err := base.LockIfUnchanged(path)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
		fmt.Println("locked")
		if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".new", path); err != nil {
			t.Fatal(err)
		}
		return
	}

	path := filepath.Join(t.TempDir(), "config.yaml")
	if _, err := config.WriteConfigFile(path, []byte(original), nil); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".new", []byte(management), 0o600); err != nil {
		t.Fatal(err)
	}
	base, err := readConfigMirror(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestConfigMirrorWaitsForManagementLock$")
	cmd.Env = append(os.Environ(), "SYNTHETIC_CONFIG_MIRROR_PATH="+path)
	cmd.Stderr = os.Stderr
	input, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(errors.Join(err, input.Close()))
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			cancel()
			_ = cmd.Wait()
		}
	}()
	if line, err := bufio.NewReader(output).ReadString('\n'); err != nil || line != "locked\n" {
		t.Fatalf("management writer did not acquire the lock: %q, %v", line, err)
	}
	result := make(chan error, 1)
	go func() { result <- base.install(path, []byte(remote)) }()
	select {
	case err := <-result:
		t.Fatalf("mirror finished while the management writer held the lock: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if err := input.Close(); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	waited = true
	if err != nil {
		t.Fatalf("management writer: %v", err)
	}
	select {
	case err := <-result:
		if !errors.Is(err, errConfigMirrorChanged) {
			t.Fatalf("stale mirror: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("mirror did not return after lock release")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != management {
		t.Fatalf("mirror overwrote management config: %v", err)
	}
}

func TestConfigMirrorPreservesMatchingFileAndRejectsMetadataChanges(t *testing.T) {
	for _, change := range []string{"unchanged", "mtime", "mode"} {
		t.Run(
			change, func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "config.yaml")
				data := []byte("port: 8317\n")
				if err := os.WriteFile(path, data, 0o600); err != nil {
					t.Fatal(err)
				}
				base, err := readConfigMirror(path)
				if err != nil {
					t.Fatal(err)
				}
				switch change {
				case "mtime":
					old := time.Unix(1_000_000, 0)
					if err := os.Chtimes(path, old, old); err != nil {
						t.Fatal(err)
					}
				case "mode":
					if err := os.Chmod(path, 0o400); err != nil {
						t.Fatal(err)
					}
				}
				before, err := os.Stat(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := base.install(path, data); change == "unchanged" && err != nil ||
					change != "unchanged" && !errors.Is(err, errConfigMirrorChanged) {
					t.Fatalf("install after %s: %v", change, err)
				}
				after, err := os.Stat(path)
				if err != nil || !os.SameFile(
					before, after,
				) || before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) {
					t.Fatalf("install replaced matching bytes or changed their metadata: %v", err)
				}
			},
		)
	}
}

func TestConfigMirrorRejectsSymlinkAndOversize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, make([]byte, config.MaxRemoteConfigBytes), 0o600); err != nil {
		t.Fatal(err)
	}
	base, err := readConfigMirror(path)
	if err != nil || len(base.Data) != config.MaxRemoteConfigBytes {
		t.Fatalf("read config at size limit: %v", err)
	}
	if err := os.Truncate(path, config.MaxRemoteConfigBytes+1); err != nil {
		t.Fatal(err)
	}
	if _, err := readConfigMirror(path); err == nil || !strings.Contains(err.Error(), "10 MiB") {
		t.Fatalf("oversize config: %v", err)
	}
	const data = "port: 8317\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	base, err = readConfigMirror(path)
	if err != nil {
		t.Fatal(err)
	}
	target := path + ".original"
	if err := os.Rename(path, target); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if _, err := readConfigMirror(path); err == nil {
		t.Fatal("mirror read followed a final symlink")
	}
	if err := base.install(path, []byte("port: 8318\n")); !errors.Is(err, errConfigMirrorChanged) {
		t.Fatalf("mirror accepted a symlink in place of its snapshot: %v", err)
	}
	if current, err := os.ReadFile(target); err != nil || !bytes.Equal(current, []byte(data)) {
		t.Fatalf("mirror replaced the symlink target: %v", err)
	}
}
