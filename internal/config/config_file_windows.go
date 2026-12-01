//go:build windows

package config

import (
	"os"

	"golang.org/x/sys/windows"
)

func lockConfigWriteFile(file *os.File) error {
	return windows.LockFileEx(
		windows.Handle(file.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, &windows.Overlapped{},
	)
}
