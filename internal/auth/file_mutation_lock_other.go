//go:build !unix && !windows

package auth

import (
	"errors"
	"os"
)

func tryLockTokenFile(*os.File) (bool, error) {
	return false, errors.ErrUnsupported
}
