package watcher

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	authfile "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/watcher/synthesizer"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

type authFileRead struct {
	info os.FileInfo
	hash [sha256.Size]byte
}

func openAuthFileRoot(path, authDir string) (*os.Root, string, error) {
	absDir, err := filepath.Abs(authDir)
	if err != nil {
		return nil, "", err
	}
	absPath, err := filepath.Abs(path)
	if err != nil {
		return nil, "", err
	}
	relative, err := filepath.Rel(absDir, absPath)
	if err != nil || relative == "." || !filepath.IsLocal(relative) {
		return nil, "", fmt.Errorf("auth source is outside the current directory")
	}
	root, err := os.OpenRoot(absDir)
	if err != nil {
		return nil, "", fmt.Errorf("auth directory unavailable: %v", err)
	}
	return root, relative, nil
}

func readAuthFile(path, authDir string) (data []byte, observed authFileRead, err error) {
	root, relative, err := openAuthFileRoot(path, authDir)
	if err != nil {
		return nil, authFileRead{}, err
	}
	defer func() {
		if errClose := root.Close(); errClose != nil {
			log.WithError(errClose).Warn("failed to close auth directory after reading")
		}
	}()
	info, err := root.Lstat(relative)
	if err != nil {
		return nil, authFileRead{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		info, err = root.Stat(relative)
		if err != nil {
			return nil, authFileRead{}, fmt.Errorf("auth file target is unavailable: %v", err)
		}
	}
	if !info.Mode().IsRegular() {
		return nil, authFileRead{}, fmt.Errorf("auth path is not a regular file")
	}
	file, err := root.Open(relative)
	if err != nil {
		return nil, authFileRead{}, fmt.Errorf("could not open observed auth file: %v", err)
	}
	defer func() {
		if errClose := file.Close(); errClose != nil {
			data, observed = nil, authFileRead{}
			err = errors.Join(err, fmt.Errorf("close observed auth file: %w", errClose))
		}
	}()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return nil, authFileRead{}, fmt.Errorf("auth file changed while opening")
	}
	data, err = io.ReadAll(file)
	if err != nil {
		return nil, authFileRead{}, fmt.Errorf("could not read observed auth file: %v", err)
	}
	current, err := root.Stat(relative)
	if err != nil || !os.SameFile(opened, current) || opened.Size() != int64(len(data)) ||
		current.Size() != opened.Size() || !current.ModTime().Equal(opened.ModTime()) {
		return nil, authFileRead{}, fmt.Errorf("auth file changed while reading")
	}
	return data, authFileRead{info: current, hash: sha256.Sum256(data)}, nil
}

func (r authFileRead) matches(other authFileRead) bool {
	return r.hash == other.hash && os.SameFile(r.info, other.info)
}

// Only a missing entry inside an available auth directory confirms removal.
func authFileMissing(path, authDir string) (missing bool, err error) {
	root, relative, err := openAuthFileRoot(path, authDir)
	if err != nil {
		return false, err
	}
	defer func() {
		if errClose := root.Close(); errClose != nil {
			missing = false
			err = errors.Join(err, fmt.Errorf("close auth directory: %w", errClose))
		}
	}()
	if _, err := root.Lstat(relative); !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	return true, nil
}

// FileAuthPath identifies a local credential source, including file-backed virtual identities.
func FileAuthPath(auth *coreauth.Auth) string {
	if auth == nil {
		return ""
	}
	path := auth.Attributes[coreauth.AttributePath]
	switch auth.AuthSourceKind() {
	case coreauth.AuthSourceFile:
		if path == "" {
			path = auth.Attributes[coreauth.AttributeSource]
		}
	case coreauth.AuthSourceGit, coreauth.AuthSourceObjectStore, coreauth.AuthSourcePostgres:
	case coreauth.AuthSourceMemory:
		if auth.Attributes[coreauth.PersistedSHA256Attribute] == "" {
			return ""
		}
	default:
		return ""
	}
	return strings.TrimSpace(path)
}

func (w *Watcher) normalizedFilePath(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	abs, err := filepath.Abs(strings.TrimSpace(path))
	if err != nil {
		return ""
	}
	return w.normalizeAuthPath(abs)
}

func (w *Watcher) inAuthDirectory(path, authDir string) bool {
	return pathWithinDirectory(w.normalizedFilePath(path), w.normalizedFilePath(authDir))
}

// SameAuthFile reports whether both paths name the same credential slot.
func SameAuthFile(first, second string) bool {
	if first == "" || second == "" {
		return false
	}
	one, errOne := filepath.Abs(first)
	two, errTwo := filepath.Abs(second)
	return errOne == nil && errTwo == nil && (one == two || runtime.GOOS == "windows" && strings.EqualFold(one, two))
}

// FileAuthRemovalCheck returns a proof to revalidate under Manager's mutation lock.
// A nil proof preserves an identity still present in the file; errors preserve uncertain state.
func (w *Watcher) FileAuthRemovalCheck(
	ctx context.Context,
	path, id string,
	wholeFile bool,
) (func(context.Context) (bool, error), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w.clientsMutex.RLock()
	cfg, dir, parser := w.config, w.authDir, w.pluginAuthParser
	w.clientsMutex.RUnlock()
	if cfg == nil || dir == "" || w.stopped.Load() {
		return nil, fmt.Errorf("auth file snapshot is unavailable")
	}
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	authDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	active := w.inAuthDirectory(path, authDir)
	var observed authFileRead
	if active {
		unlock := authfile.LockFileMutation(path)
		data, read, errRead := readAuthFile(path, authDir)
		unlock()
		if errRead != nil && !errors.Is(errRead, os.ErrNotExist) {
			return nil, errRead
		}
		if errRead == nil {
			parsed, errParse := synthesizer.SynthesizeAuthFile(
				&synthesizer.SynthesisContext{
					Config: cfg, AuthDir: authDir, Now: time.Now(), PluginAuthParser: parser,
					Context: ctx, StrictFileParsing: true,
				}, path, data,
			)
			if errParse != nil {
				return nil, errors.New("auth file could not be synthesized")
			}
			if wholeFile && len(parsed) == 0 {
				return nil, fmt.Errorf("auth file contains no verifiable identities")
			}
			for _, auth := range parsed {
				if auth.ID == id || runtime.GOOS == "windows" && strings.EqualFold(auth.ID, id) {
					return nil, nil
				}
			}
			observed = read
		}
	}
	return func(ctx context.Context) (bool, error) {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		unlock := authfile.LockFileMutation(path)
		defer unlock()
		w.clientsMutex.RLock()
		defer w.clientsMutex.RUnlock()
		if cfg != w.config || dir != w.authDir || w.stopped.Load() {
			return false, nil
		}
		if !active {
			return true, nil
		}
		if observed.info == nil {
			return authFileMissing(path, authDir)
		}
		_, current, err := readAuthFile(path, authDir)
		return err == nil && observed.matches(current), err
	}, nil
}
