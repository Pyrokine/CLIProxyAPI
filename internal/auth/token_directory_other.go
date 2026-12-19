//go:build !linux

package auth

import (
	"os"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
)

func OpenTokenDirectory(path string) (*os.Root, error) {
	return util.OpenOrCreateDirectoryRoot(path, 0o700)
}
