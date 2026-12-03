//go:build !unix

package management

import (
	"os"
	"path/filepath"
)

func openLogFileNoFollow(path string) (*os.File, error) {
	// Resolve the log name relative to its directory handle.
	return os.OpenInRoot(filepath.Dir(path), filepath.Base(path))
}

func isLogSymlinkError(error) bool {
	return false
}
