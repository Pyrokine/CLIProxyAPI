//go:build aix || solaris

package config

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func lockConfigWriteFile(file *os.File) error {
	lock := unix.Flock_t{Type: unix.F_WRLCK, Whence: 0, Start: 0, Len: 0}
	for {
		err := unix.FcntlFlock(file.Fd(), unix.F_SETLKW, &lock)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
