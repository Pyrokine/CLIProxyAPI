package auth

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
)

// ReadTokenFile reads a regular credential at a non-redirected path.
func ReadTokenFile(path string) ([]byte, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	canonical, err := filepath.EvalSymlinks(absolute)
	if err != nil {
		return nil, err
	}
	if rel, err := filepath.Rel(absolute, canonical); err != nil || rel != "." {
		return nil, fmt.Errorf("token target contains a redirected path")
	}
	root, err := os.OpenRoot(filepath.Dir(absolute))
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	name := filepath.Base(path)
	info, err := root.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("token target is not a regular file")
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, opened) {
		return nil, fmt.Errorf("token target changed during open")
	}
	return io.ReadAll(file)
}

// WriteTokenFileAtomic publishes payload without exposing a partially written credential.
func WriteTokenFileAtomic(path string, payload []byte) error {
	return PublishTokenFile(
		path,
		func(candidatePath string) error {
			file, errCreate := os.OpenFile(candidatePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if errCreate != nil {
				return errCreate
			}
			written, errWrite := file.Write(payload)
			if errWrite != nil {
				_ = file.Close()
				return errWrite
			}
			if written != len(payload) {
				_ = file.Close()
				return io.ErrShortWrite
			}
			return file.Close()
		},
	)
}

func SecureTokenFile(path string) error {
	pathInfo, errInfo := os.Lstat(path)
	if errInfo != nil {
		return errInfo
	}
	if !pathInfo.Mode().IsRegular() {
		return fmt.Errorf("token target is not a regular file")
	}
	file, errOpen := os.OpenFile(path, os.O_RDWR, 0o600)
	if errOpen != nil {
		return errOpen
	}
	openInfo, errStat := file.Stat()
	if errStat != nil {
		_ = file.Close()
		return errStat
	}
	verifiedInfo, errVerify := os.Lstat(path)
	if errVerify != nil || !verifiedInfo.Mode().IsRegular() ||
		!os.SameFile(pathInfo, openInfo) || !os.SameFile(openInfo, verifiedInfo) {
		_ = file.Close()
		return fmt.Errorf("token target changed during security validation")
	}
	if errSecure := util.SecurePrivateFile(file, false); errSecure != nil {
		_ = file.Close()
		return errSecure
	}
	return file.Close()
}

// TokenFilePublicationError 表示文件已替换，但权限或目录同步未完成
// Path 区分实际凭据与 Provider 内部的暂存文件，调用方应保留结果不确定的状态
type TokenFilePublicationError struct {
	Path string
	Err  error
}

func (e *TokenFilePublicationError) Error() string {
	return fmt.Sprintf("token file replaced but durability confirmation failed: %v", e.Err)
}

//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (e *TokenFilePublicationError) Unwrap() error {
	return e.Err
}

// PublishTokenFile stages a provider-owned write and atomically replaces the live credential.
func PublishTokenFile(path string, writeCandidate func(string) error) error {
	if writeCandidate == nil {
		return fmt.Errorf("token file writer is nil")
	}
	dir := filepath.Dir(path)
	root, errRoot := util.OpenOrCreateDirectoryRoot(dir, 0o700)
	if errRoot != nil {
		return fmt.Errorf("secure token directory: %w", errRoot)
	}
	if errCloseRoot := root.Close(); errCloseRoot != nil {
		return fmt.Errorf("close token directory root: %w", errCloseRoot)
	}
	candidate, errCreate := os.CreateTemp(dir, ".token-candidate-*")
	if errCreate != nil {
		return fmt.Errorf("create token candidate: %w", errCreate)
	}
	candidatePath := candidate.Name()
	if errClose := candidate.Close(); errClose != nil {
		_ = os.Remove(candidatePath)
		return fmt.Errorf("close token candidate placeholder: %w", errClose)
	}
	if errRemove := os.Remove(candidatePath); errRemove != nil {
		return fmt.Errorf("remove token candidate placeholder: %w", errRemove)
	}
	defer func() { _ = os.Remove(candidatePath) }()

	if errWrite := writeCandidate(candidatePath); errWrite != nil {
		return fmt.Errorf("write token candidate: %w", errWrite)
	}
	candidateInfo, errInfo := os.Lstat(candidatePath)
	if errInfo != nil {
		return fmt.Errorf("inspect token candidate: %w", errInfo)
	}
	if !candidateInfo.Mode().IsRegular() {
		return fmt.Errorf("token candidate is not a regular file")
	}
	candidateFile, errOpen := os.OpenFile(candidatePath, os.O_RDWR, 0o600)
	if errOpen != nil {
		return fmt.Errorf("open token candidate: %w", errOpen)
	}
	openInfo, errStat := candidateFile.Stat()
	if errStat != nil {
		_ = candidateFile.Close()
		return fmt.Errorf("stat token candidate: %w", errStat)
	}
	pathInfo, errPathInfo := os.Lstat(candidatePath)
	if errPathInfo != nil || !pathInfo.Mode().IsRegular() || !os.SameFile(
		candidateInfo, openInfo,
	) || !os.SameFile(openInfo, pathInfo) {
		_ = candidateFile.Close()
		return fmt.Errorf("token candidate changed before publication")
	}
	if errSecure := util.SecurePrivateFile(candidateFile, false); errSecure != nil {
		_ = candidateFile.Close()
		return fmt.Errorf("secure token candidate: %w", errSecure)
	}
	if errSync := candidateFile.Sync(); errSync != nil {
		_ = candidateFile.Close()
		return fmt.Errorf("sync token candidate: %w", errSync)
	}
	if errClose := candidateFile.Close(); errClose != nil {
		return fmt.Errorf("close token candidate: %w", errClose)
	}
	if targetInfo, errTarget := os.Lstat(path); errTarget == nil {
		if !targetInfo.Mode().IsRegular() {
			return fmt.Errorf("token target is not a regular file")
		}
	} else if !os.IsNotExist(errTarget) {
		return fmt.Errorf("inspect token target: %w", errTarget)
	}
	if errReplace := replaceTokenFile(candidatePath, path); errReplace != nil {
		return fmt.Errorf("publish token file: %w", errReplace)
	}
	if errSecure := SecureTokenFile(path); errSecure != nil {
		return &TokenFilePublicationError{Path: path, Err: fmt.Errorf("secure published token file: %w", errSecure)}
	}
	if runtime.GOOS != "windows" {
		directory, errOpenDir := os.Open(dir)
		if errOpenDir != nil {
			return &TokenFilePublicationError{Path: path, Err: fmt.Errorf("open token directory: %w", errOpenDir)}
		}
		if errSyncDir := directory.Sync(); errSyncDir != nil {
			_ = directory.Close()
			return &TokenFilePublicationError{Path: path, Err: fmt.Errorf("sync token directory: %w", errSyncDir)}
		}
		if errCloseDir := directory.Close(); errCloseDir != nil {
			return &TokenFilePublicationError{Path: path, Err: fmt.Errorf("close token directory: %w", errCloseDir)}
		}
	}
	return nil
}
