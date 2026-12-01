//go:build !aix && !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !solaris && !windows

package config

import (
	"errors"
	"os"
)

func lockConfigWriteFile(*os.File) error {
	return errors.New("cross-process configuration writes are unsupported on this platform")
}
