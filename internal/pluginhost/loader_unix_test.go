//go:build cgo && linux

package pluginhost

import (
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestFusionLinuxPluginPreflightPreservesABI1AndRejectsMismatch(t *testing.T) {
	compiler, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("C compiler unavailable")
	}
	for _, version := range []int{1, 2} {
		t.Run(
			fmt.Sprint(version), func(t *testing.T) {
				dir := t.TempDir()
				source, library := filepath.Join(dir, "sample.c"), filepath.Join(dir, "sample.so")
				code := fmt.Sprintf(
					`#include <stddef.h>
#include <stdint.h>
typedef struct { void *data; size_t size; } buffer;
typedef struct {
    uint32_t version;
    int (*call)(const char *, const uint8_t *, size_t, buffer *);
    void (*release)(void *, size_t);
    void (*shutdown)(void);
} abi;
static int invoke(const char *method, const uint8_t *in, size_t size, buffer *out) {
    out->data = 0; out->size = 0; return 0;
}
static void release(void *ptr, size_t len) {}
int cliproxy_plugin_init(const void *host, abi *out) {
    out->version = %d; out->call = invoke; out->release = release; out->shutdown = 0; return 0;
}`, version,
				)
				if err := os.WriteFile(source, []byte(code), 0o600); err != nil {
					t.Fatal(err)
				}
				cmd := exec.CommandContext(t.Context(), compiler, "-shared", "-fPIC", source, "-o", library)
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("compile synthetic shared library: %v: %s", err, output)
				}
				binary, err := os.ReadFile(library)
				if err != nil {
					t.Fatal(err)
				}
				file := pluginFile{ID: "synthetic-abi", Path: library, digest: fmt.Sprintf("%x", sha256.Sum256(binary))}
				client, err := (dynamicLibraryLoader{}).Open(file, New())
				if version == 1 {
					if err != nil {
						t.Fatal(err)
					}
					client.Shutdown()
				} else if err == nil || !strings.Contains(err.Error(), "preflight rejected") {
					t.Fatalf("mismatched ABI returned %v", err)
				}
				if _, ok := nativePluginPreflight.results.Load(file.ID + ":" + file.digest); !ok {
					t.Fatal("ABI result was not retained by content digest")
				}
			},
		)
	}
}
