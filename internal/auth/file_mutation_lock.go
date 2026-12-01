package auth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
)

type fileMutationLock struct {
	ready chan struct{}
	refs  int
}

type fileMutationLockSet struct {
	sync.Mutex
	byPath map[string]*fileMutationLock
}

var fileMutationLocks = fileMutationLockSet{byPath: make(map[string]*fileMutationLock)}

// LockFileMutation serializes process-local mutations and watcher reads of one auth file.
func LockFileMutation(path string) func() {
	unlock, _ := LockFileMutationContext(context.Background(), path)
	return unlock
}

// LockFileMutationContext allows waiting writers to abandon a local file lock.
func LockFileMutationContext(ctx context.Context, path string) (func(), error) {
	return fileMutationLocks.acquire(ctx, fileMutationLockKey(path))
}

func (locks *fileMutationLockSet) acquire(ctx context.Context, key string) (func(), error) {
	locks.Lock()
	lock := locks.byPath[key]
	if lock == nil {
		lock = &fileMutationLock{ready: make(chan struct{}, 1)}
		lock.ready <- struct{}{}
		locks.byPath[key] = lock
	}
	lock.refs++
	locks.Unlock()

	release := func() {
		locks.Lock()
		lock.refs--
		if lock.refs == 0 {
			delete(locks.byPath, key)
		}
		locks.Unlock()
	}
	select {
	case <-ctx.Done():
		release()
		return nil, ctx.Err()
	case <-lock.ready:
	}
	unlock := sync.OnceFunc(
		func() {
			lock.ready <- struct{}{}
			release()
		},
	)
	if err := ctx.Err(); err != nil {
		unlock()
		return nil, err
	}
	return unlock, nil
}

type tokenFileLockKey struct{}

type tokenFileLock struct {
	path   string
	active atomic.Bool
}

var tokenFileLocks = fileMutationLockSet{byPath: make(map[string]*fileMutationLock)}

// LockTokenFileMutation excludes watcher reads as well as other local-store writers.
func LockTokenFileMutation(ctx context.Context, path string) (context.Context, func(), error) {
	unlockLocal, err := LockFileMutationContext(ctx, path)
	if err != nil {
		return nil, nil, err
	}
	lockedCtx, unlockFile, err := LockTokenFile(ctx, path)
	if err != nil {
		unlockLocal()
		return nil, nil, err
	}
	return lockedCtx, func() {
		unlockFile()
		unlockLocal()
	}, nil
}

// LockTokenFile coordinates local-store commits through a sidecar that survives credential replacement.
// Pass the returned context to nested store calls; release the lock after they return.
func LockTokenFile(ctx context.Context, path string) (context.Context, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if strings.TrimSpace(path) == "" || filepath.Base(path) == "." || filepath.Base(path) == ".." {
		return nil, nil, errors.New("invalid credential path")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, nil, err
	}
	dir, name := filepath.Dir(absolute), filepath.Base(absolute)
	if dir == absolute {
		return nil, nil, errors.New("credential path is a filesystem root")
	}
	key := fileMutationLockKey(absolute)
	if held, ok := ctx.Value(tokenFileLockKey{}).(*tokenFileLock); ok && held.path == key && held.active.Load() {
		return ctx, func() {}, nil
	}
	unlockProcess, err := tokenFileLocks.acquire(ctx, key)
	if err != nil {
		return nil, nil, err
	}
	file, err := openTokenFileLock(ctx, dir, name)
	if err != nil {
		unlockProcess()
		return nil, nil, fmt.Errorf("credential file lock: %w", err)
	}
	held := &tokenFileLock{path: key}
	held.active.Store(true)
	return context.WithValue(ctx, tokenFileLockKey{}, held), sync.OnceFunc(
		func() {
			held.active.Store(false)
			_ = file.Close()
			unlockProcess()
		},
	), nil
}

func openTokenFileLock(ctx context.Context, dir, name string) (*os.File, error) {
	// Keeping the basename in a directory also preserves the filesystem's case and name-length rules.
	root, err := util.OpenOrCreateDirectoryRoot(filepath.Join(dir, ".auth-file-locks", name), 0o700)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	const entry = "lock"
	if info, errStat := root.Lstat(entry); errStat == nil && !info.Mode().IsRegular() {
		return nil, errors.New("credential lock is not a regular file")
	} else if errStat != nil && !errors.Is(errStat, os.ErrNotExist) {
		return nil, errStat
	}
	file, err := root.OpenFile(entry, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	locked := false
	defer func() {
		if !locked {
			_ = file.Close()
		}
	}()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != 0 {
		return nil, errors.New("credential lock is not an empty regular file")
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if err = ctx.Err(); err != nil {
			return nil, err
		}
		acquired, errLock := tryLockTokenFile(file)
		if errLock != nil {
			return nil, errLock
		}
		if acquired {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
	current, err := root.Lstat(entry)
	if err != nil || !os.SameFile(info, current) {
		return nil, errors.New("credential lock changed during acquisition")
	}
	if err = util.SecurePrivateFile(file, false); err != nil {
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		return nil, err
	}
	locked = true
	return file, nil
}

func fileMutationLockKey(path string) string {
	path = strings.TrimSpace(path)
	if absolute, errAbsolute := filepath.Abs(path); errAbsolute == nil {
		path = absolute
	}
	path = filepath.Clean(path)
	if runtime.GOOS == "windows" {
		path = strings.ToLower(path)
	}
	return path
}
