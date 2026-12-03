package config

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
)

var (
	ErrConfigFileChanged      = errors.New("config file changed during save")
	ErrConfigDirectorySync    = errors.New("config changed but parent directory sync failed")
	errConfigMirrorNotRegular = errors.New("config path must be a regular file")
)

// FileSnapshot identifies the bytes and file a configuration transaction started from.
type FileSnapshot struct {
	Data   []byte
	target string
	info   os.FileInfo
	mirror bool
}

func (s FileSnapshot) Exists() bool { return s.info != nil }

// ReadConfigFile reads from one descriptor, so the data and identity refer to the same file.
func ReadConfigFile(path string) (FileSnapshot, error) {
	target, err := resolveAtomicWriteTarget(path)
	if err != nil {
		return FileSnapshot{}, err
	}
	return readConfigFileTarget(target, false)
}

// ReadConfigMirrorFile bounds the read and rejects symlinks at the final component.
func ReadConfigMirrorFile(path string) (FileSnapshot, error) {
	target, err := resolveConfigMirrorTarget(path)
	if err != nil {
		return FileSnapshot{}, err
	}
	return readConfigFileTarget(target, true)
}

// ReadRemoteConfigBytes reads at most one byte past the supported config size.
func ReadRemoteConfigBytes(reader io.Reader) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(reader, MaxRemoteConfigBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > MaxRemoteConfigBytes {
		return nil, errors.New("remote config exceeds 10 MiB")
	}
	return data, nil
}

func readConfigFileTarget(target string, mirror bool) (FileSnapshot, error) {
	snapshot := FileSnapshot{target: target, mirror: mirror}
	stat := os.Stat
	if mirror {
		stat = os.Lstat
	}
	entry, err := stat(target)
	if errors.Is(err, os.ErrNotExist) {
		return snapshot, nil
	}
	if err != nil {
		return FileSnapshot{}, err
	}
	if !entry.Mode().IsRegular() {
		if mirror {
			return FileSnapshot{}, errConfigMirrorNotRegular
		}
		if entry.IsDir() {
			return FileSnapshot{}, &os.PathError{Op: "read", Path: target, Err: syscall.EISDIR}
		}
		return FileSnapshot{}, errors.New("config path is not a regular file")
	}
	file, err := os.Open(target)
	if err != nil {
		if mirror && errors.Is(err, os.ErrNotExist) {
			return FileSnapshot{}, ErrConfigFileChanged
		}
		return FileSnapshot{}, err
	}
	defer func() { _ = file.Close() }()
	snapshot.info, err = file.Stat()
	if err != nil {
		return FileSnapshot{}, err
	}
	if !mirror {
		if !snapshot.info.Mode().IsRegular() {
			return FileSnapshot{}, errors.New("config path is not a regular file")
		}
		snapshot.Data, err = io.ReadAll(file)
		return snapshot, err
	}
	if !sameMirrorFile(entry, snapshot.info) {
		return FileSnapshot{}, ErrConfigFileChanged
	}
	snapshot.Data, err = ReadRemoteConfigBytes(file)
	if err != nil {
		return FileSnapshot{}, err
	}
	current, err := os.Lstat(target)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return FileSnapshot{}, err
	}
	if current == nil || !sameMirrorFile(snapshot.info, current) {
		return FileSnapshot{}, ErrConfigFileChanged
	}
	return snapshot, nil
}

func sameMirrorFile(before, after os.FileInfo) bool {
	return os.SameFile(before, after) && before.Mode() == after.Mode() && before.Size() == after.Size() &&
		before.ModTime().Equal(after.ModTime())
}

func (s FileSnapshot) Check(path string) error {
	resolve := resolveAtomicWriteTarget
	if s.mirror {
		resolve = resolveConfigMirrorTarget
	}
	target, err := resolve(path)
	if errors.Is(err, os.ErrNotExist) {
		return ErrConfigFileChanged
	}
	if err != nil {
		return err
	}
	return s.checkTarget(target)
}

func (s FileSnapshot) checkTarget(target string) error {
	if target != s.target {
		return ErrConfigFileChanged
	}
	current, err := readConfigFileTarget(target, s.mirror)
	if errors.Is(err, errConfigMirrorNotRegular) {
		return ErrConfigFileChanged
	}
	if err != nil {
		return err
	}
	if current.Exists() != s.Exists() {
		return ErrConfigFileChanged
	}
	if s.Exists() {
		sameFile := os.SameFile
		if s.mirror {
			sameFile = sameMirrorFile
		}
		if !sameFile(s.info, current.info) || !bytes.Equal(current.Data, s.Data) {
			return ErrConfigFileChanged
		}
	}
	return nil
}

// LockIfUnchanged checks the original snapshot under the same lock used by YAML writers.
// The caller holds the lock until publication or rollback finishes.
func (s FileSnapshot) LockIfUnchanged(path string) (func(), error) {
	if s.target == "" {
		return nil, ErrConfigFileChanged
	}
	release, err := acquireConfigWriteLock(s.target)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrConfigFileChanged
	}
	if err != nil {
		return nil, err
	}
	if err := s.Check(path); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

func resolveConfigMirrorTarget(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	target, err := resolveConfigParent(abs)
	if errors.Is(err, os.ErrNotExist) {
		return abs, nil
	}
	return target, err
}

func resolveAtomicWriteTarget(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if _, err := os.Lstat(abs); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return "", err
		}
		return filepath.EvalSymlinks(abs)
	}
	return resolveConfigParent(abs)
}

func resolveConfigParent(abs string) (string, error) {
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(abs)), nil
}

// WriteConfigFile publishes bytes atomically. A non-nil base requires the original identity and contents to match.
// ErrConfigDirectorySync is returned with the published snapshot when the rename succeeds but directory sync fails.
func WriteConfigFile(path string, data []byte, base *FileSnapshot) (FileSnapshot, error) {
	return writeConfigFile(path, data, base, syncParentDirectory)
}

func writeConfigFile(path string, data []byte, base *FileSnapshot, syncDir func(string) error) (FileSnapshot, error) {
	target, err := resolveAtomicWriteTarget(path)
	if base != nil && errors.Is(err, os.ErrNotExist) {
		return FileSnapshot{}, ErrConfigFileChanged
	}
	if err != nil {
		return FileSnapshot{}, err
	}
	dir := filepath.Dir(target)
	file, err := os.CreateTemp(dir, ".cpa-config-tmp-")
	if err != nil {
		return FileSnapshot{}, err
	}
	tempPath := file.Name()
	defer func() {
		_ = file.Close()
		if tempPath != "" {
			_ = os.Remove(tempPath)
		}
	}()
	if err := file.Chmod(0o600); err != nil {
		return FileSnapshot{}, err
	}
	if n, err := file.Write(data); err != nil {
		return FileSnapshot{}, err
	} else if n != len(data) {
		return FileSnapshot{}, io.ErrShortWrite
	}
	if err := file.Sync(); err != nil {
		return FileSnapshot{}, err
	}
	info, err := file.Stat()
	if err != nil {
		return FileSnapshot{}, err
	}
	if err := file.Close(); err != nil {
		return FileSnapshot{}, err
	}

	var release func()
	if base == nil {
		release, err = acquireConfigWriteLock(target)
	} else {
		if target != base.target {
			return FileSnapshot{}, ErrConfigFileChanged
		}
		release, err = base.LockIfUnchanged(path)
	}
	if err != nil {
		return FileSnapshot{}, err
	}
	defer release()
	if err := os.Rename(tempPath, target); err != nil {
		return FileSnapshot{}, configReplaceError(err)
	}
	tempPath = ""
	written := FileSnapshot{target: target, Data: bytes.Clone(data), info: info}
	if err := syncDir(dir); err != nil {
		return written, fmt.Errorf("%w: %w", ErrConfigDirectorySync, err)
	}
	return written, nil
}

// RemoveConfigFile removes only the exact file a transaction published.
func RemoveConfigFile(path string, snapshot FileSnapshot) error {
	if !snapshot.Exists() {
		return ErrConfigFileChanged
	}
	release, err := snapshot.LockIfUnchanged(path)
	if err != nil {
		return err
	}
	defer release()
	if err := os.Remove(snapshot.target); err != nil {
		return err
	}
	return syncParentDirectory(filepath.Dir(snapshot.target))
}

// FileLockPath returns the sidecar name for a resolved config target.
func FileLockPath(target string) string {
	name := filepath.Base(target)
	if runtime.GOOS == "windows" {
		name = strings.ToLower(name)
	}
	return filepath.Join(filepath.Dir(target), fmt.Sprintf(".cpa-config-%x.lock", sha256.Sum256([]byte(name))))
}

func acquireConfigWriteLock(target string) (func(), error) {
	return openConfigWriteLock(FileLockPath(target))
}
