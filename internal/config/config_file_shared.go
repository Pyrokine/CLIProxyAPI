package config

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
)

var configWriteLocks struct {
	sync.Mutex
	paths map[string]*configWriteLock
}

type configWriteLock struct {
	sync.Mutex
	users int
}

func openConfigWriteLock(path string) (func(), error) {
	// Some platforms associate advisory locks with the process, not with each descriptor.
	configWriteLocks.Lock()
	lock := configWriteLocks.paths[path]
	if lock == nil {
		if configWriteLocks.paths == nil {
			configWriteLocks.paths = make(map[string]*configWriteLock)
		}
		lock = new(configWriteLock)
		configWriteLocks.paths[path] = lock
	}
	lock.users++
	configWriteLocks.Unlock()
	lock.Lock()
	unlock := func() {
		lock.Unlock()
		configWriteLocks.Lock()
		lock.users--
		if lock.users == 0 {
			delete(configWriteLocks.paths, path)
		}
		configWriteLocks.Unlock()
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if errors.Is(err, os.ErrExist) {
		entry, statErr := os.Lstat(path)
		if statErr != nil || !entry.Mode().IsRegular() {
			unlock()
			return nil, errors.New("config write lock is not a regular file")
		}
		file, err = os.OpenFile(path, os.O_RDWR, 0)
	}
	if err != nil {
		unlock()
		return nil, err
	}
	opened, openErr := file.Stat()
	entry, statErr := os.Lstat(path)
	if openErr != nil || statErr != nil || !entry.Mode().IsRegular() || !os.SameFile(opened, entry) {
		_ = file.Close()
		unlock()
		return nil, errors.New("config write lock is not a regular file")
	}
	if err := lockConfigWriteFile(file); err != nil {
		_ = file.Close()
		unlock()
		return nil, fmt.Errorf("lock config write: %w", err)
	}
	return func() {
		_ = file.Close()
		unlock()
	}, nil
}

func configReplaceError(err error) error {
	if errors.Is(err, syscall.EBUSY) {
		return fmt.Errorf("replace config file: %w; mount the config directory instead of a single config file", err)
	}
	return err
}
