package codex

import (
	"errors"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

func syncJournalParents(authDir string) (err error) {
	base, err := os.Open(authDir)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, base.Close()) }()
	if err = base.Sync(); err != nil {
		return err
	}
	var device unix.Stat_t
	if err = unix.Fstat(int(base.Fd()), &device); err != nil {
		return err
	}
	for parent := filepath.Dir(authDir); ; parent = filepath.Dir(parent) {
		var info unix.Stat_t
		if err = unix.Lstat(parent, &info); err != nil {
			return err
		}
		if info.Dev != device.Dev {
			return nil
		}
		if info.Mode&unix.S_IFMT != unix.S_IFDIR {
			return errors.New("refresh journal ancestor is not a directory")
		}
		if err = syncJournalDirectory(parent); err != nil {
			var pathErr *os.PathError
			if !errors.As(err, &pathErr) || pathErr.Op != "open" || !errors.Is(err, os.ErrPermission) {
				return err
			}
			// The grant file, journal and auth directory were synced directly on this filesystem.
			if syncErr := unix.Syncfs(int(base.Fd())); syncErr != nil {
				return errors.Join(err, syncErr)
			}
			return nil
		}
		if filepath.Dir(parent) == parent {
			return nil
		}
	}
}
