package pluginhost

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/pluginstore"
	log "github.com/sirupsen/logrus"
)

func preparePluginFileSnapshots(
	files []pluginFile,
	items map[string]runtimeItemConfig,
	scanned []pluginFile,
) ([]pluginFile, string, error) {
	if len(files) == 0 {
		return files, "", nil
	}
	dir, errDir := os.MkdirTemp("", "cliproxy-plugin-snapshot-")
	if errDir != nil {
		return nil, "", fmt.Errorf("create plugin snapshot directory: %w", errDir)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(dir)
		}
	}()
	if errChmod := os.Chmod(dir, 0o700); errChmod != nil {
		return nil, "", fmt.Errorf("secure plugin snapshot directory: %w", errChmod)
	}

	knownArtifacts := make(map[string]pluginFile, len(scanned))
	for _, file := range scanned {
		knownArtifacts[filepath.Clean(file.Path)] = file
	}
	prepared := append([]pluginFile(nil), files...)
	for index := range prepared {
		file := &prepared[index]
		item, configured := items[file.ID]
		if configured && !item.Enabled {
			continue
		}
		sourceInfo, errSource := os.Lstat(file.Path)
		if errors.Is(errSource, os.ErrNotExist) {
			continue
		}
		if errSource != nil {
			return nil, "", fmt.Errorf("inspect plugin %s: %w", file.ID, errSource)
		}
		if sourceInfo.Mode()&os.ModeSymlink != 0 || !sourceInfo.Mode().IsRegular() {
			return nil, "", fmt.Errorf("plugin artifact is not a regular file: %s", file.Path)
		}
		snapshotPath := filepath.Join(
			dir,
			fmt.Sprintf("%04d-%s%s", index, file.ID, filepath.Ext(file.Path)),
		)
		known := knownArtifacts[filepath.Clean(file.Path)]
		if known.sourceInfo != nil && (!os.SameFile(
			sourceInfo, known.sourceInfo,
		) || sourceInfo.Size() != known.sourceInfo.Size() ||
			sourceInfo.ModTime() != known.sourceInfo.ModTime()) {
			return nil, "", fmt.Errorf("plugin %s changed during discovery", file.ID)
		}
		digest, err := writePluginSnapshot(*file, sourceInfo, known.digest, snapshotPath)
		if err != nil {
			return nil, "", fmt.Errorf("snapshot plugin %s: %w", file.ID, err)
		}
		file.loadPath = snapshotPath
		file.digest = digest
		file.sourceInfo = sourceInfo
	}
	cleanup = false
	return prepared, dir, nil
}

const pluginSnapshotCacheDir = ".cliproxy-loader-cache"

func pluginSnapshotCacheName(id, digest string) string {
	if !validPluginID(id) || len(digest) != sha256.Size*2 {
		return ""
	}
	if _, err := hex.DecodeString(digest); err != nil {
		return ""
	}
	return id + "-" + digest + ".blob"
}

func openPluginSnapshotCache(source string, create bool) (*os.Root, error) {
	parent, err := os.OpenRoot(filepath.Dir(source))
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := parent.Close(); err != nil {
			log.WithError(err).Warn("pluginhost: failed to close snapshot cache parent")
		}
	}()
	if create {
		if err := parent.Mkdir(pluginSnapshotCacheDir, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
	}
	info, err := parent.Lstat(pluginSnapshotCacheDir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || (runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0) {
		return nil, fmt.Errorf("plugin snapshot cache directory is not private")
	}
	cache, err := parent.OpenRoot(pluginSnapshotCacheDir)
	if err != nil {
		return nil, err
	}
	opened, err := cache.Stat(".")
	if err != nil || !os.SameFile(info, opened) {
		return nil, errors.Join(fmt.Errorf("plugin snapshot cache directory changed while opening"), cache.Close())
	}
	return cache, nil
}

// Native loaders still use a private path so replacing a plugin cannot reuse its mapped instance.
func writePluginSnapshot(file pluginFile, sourceInfo os.FileInfo, expected, snapshotPath string) (
	digest string,
	err error,
) {
	snapshot, err := os.OpenFile(snapshotPath, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, snapshot.Close()) }()

	copySource := func(source *os.File) (string, error) {
		hash := sha256.New()
		if _, err := io.CopyN(io.MultiWriter(snapshot, hash), source, sourceInfo.Size()); err != nil {
			return "", err
		}
		return hex.EncodeToString(hash.Sum(nil)), nil
	}
	var cache *os.Root
	cacheName := pluginSnapshotCacheName(file.ID, expected)
	downstream := log.WithField("plugin_id", file.ID)
	if cacheName != "" {
		cache, err = openPluginSnapshotCache(file.Path, true)
		if err != nil {
			downstream.WithError(err).
				Warn("pluginhost: shared snapshot cache unavailable; using an isolated source copy")
		}
	}
	cacheHit := false
	if cache != nil {
		defer func() {
			if err := cache.Close(); err != nil {
				downstream.WithError(err).Warn("pluginhost: failed to close shared snapshot cache")
			}
		}()
		if cached, err := openCachedPluginSnapshot(cache, cacheName, sourceInfo.Size()); err == nil {
			digest, copyErr := copySource(cached)
			closeErr := cached.Close()
			cacheHit = copyErr == nil && closeErr == nil && digest == expected
			if !cacheHit {
				downstream.Warn("pluginhost: shared snapshot failed verification; using an isolated source copy")
				if err := snapshot.Truncate(0); err != nil {
					return "", err
				}
				if _, err := snapshot.Seek(0, io.SeekStart); err != nil {
					return "", err
				}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			downstream.WithError(err).Warn("pluginhost: ignoring invalid shared snapshot")
		}
	}

	digest = expected
	if !cacheHit {
		source, err := os.Open(file.Path)
		if err != nil {
			return "", err
		}
		opened, statErr := source.Stat()
		if statErr != nil || !os.SameFile(sourceInfo, opened) || sourceInfo.Size() != opened.Size() {
			_ = source.Close()
			return "", fmt.Errorf("artifact changed while opening")
		}
		digest, err = copySource(source)
		if err = errors.Join(err, source.Close()); err != nil {
			return "", err
		}
		if expected != "" && digest != expected {
			return "", fmt.Errorf("artifact content changed during discovery")
		}
	}
	current, err := os.Lstat(file.Path)
	if err != nil || !os.SameFile(
		sourceInfo, current,
	) || sourceInfo.Size() != current.Size() || sourceInfo.ModTime() != current.ModTime() {
		return "", fmt.Errorf("artifact changed during snapshot")
	}
	if err := snapshot.Sync(); err != nil {
		return "", err
	}
	if cache != nil && !cacheHit {
		if err := publishCachedPluginSnapshot(cache, cacheName, snapshot); err != nil {
			downstream.WithError(err).
				Warn("pluginhost: failed to persist shared snapshot; using the verified private copy")
		}
	}
	return digest, nil
}

func openCachedPluginSnapshot(cache *os.Root, name string, size int64) (*os.File, error) {
	info, err := cache.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() != size {
		return nil, fmt.Errorf("unexpected cached snapshot file or size")
	}
	file, err := cache.Open(name)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) || opened.Size() != size {
		_ = file.Close()
		return nil, fmt.Errorf("cached snapshot changed while opening")
	}
	return file, nil
}

func publishCachedPluginSnapshot(cache *os.Root, name string, snapshot *os.File) (err error) {
	if _, err := snapshot.Seek(0, io.SeekStart); err != nil {
		return err
	}
	temp := ".snapshot-" + rand.Text()
	file, err := cache.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if errRemove := cache.Remove(temp); errRemove != nil && !errors.Is(errRemove, os.ErrNotExist) {
			err = errors.Join(err, fmt.Errorf("remove temporary snapshot: %w", errRemove))
		}
	}()
	_, err = io.Copy(file, snapshot)
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	if err := cache.Link(temp, name); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	return nil
}

func removeCachedPluginSnapshot(source, name string) (err error) {
	cache, err := openPluginSnapshotCache(source, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer func() {
		if errClose := cache.Close(); errClose != nil {
			err = errors.Join(err, fmt.Errorf("close snapshot cache: %w", errClose))
		}
	}()
	if info, err := cache.Lstat(name); err == nil && info.Mode().IsRegular() {
		if err := cache.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func removePluginFileSnapshots(dir string) {
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

func preparePluginCleanupSnapshots(files []pluginFile) ([]pluginFile, error) {
	prepared := append([]pluginFile(nil), files...)
	for index := range prepared {
		file := &prepared[index]
		info, errInfo := os.Lstat(file.Path)
		if errInfo != nil {
			return nil, fmt.Errorf("inspect plugin cleanup candidate %s: %w", file.ID, errInfo)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return nil, fmt.Errorf("plugin cleanup candidate is not a regular file: %s", file.Path)
		}
		source, errOpen := os.Open(file.Path)
		if errOpen != nil {
			return nil, fmt.Errorf("open plugin cleanup candidate %s: %w", file.ID, errOpen)
		}
		openedInfo, errOpenedInfo := source.Stat()
		if errOpenedInfo != nil || !os.SameFile(info, openedInfo) {
			_ = source.Close()
			if errOpenedInfo != nil {
				return nil, fmt.Errorf("inspect opened plugin cleanup candidate %s: %w", file.ID, errOpenedInfo)
			}
			return nil, fmt.Errorf("plugin cleanup candidate changed while opening: %s", file.Path)
		}
		hash := sha256.New()
		_, errCopy := io.Copy(hash, source)
		errClose := source.Close()
		if errCopy != nil {
			return nil, fmt.Errorf("hash plugin cleanup candidate %s: %w", file.ID, errCopy)
		}
		if errClose != nil {
			return nil, fmt.Errorf("close plugin cleanup candidate %s: %w", file.ID, errClose)
		}
		verifiedInfo, errVerify := os.Lstat(file.Path)
		if errVerify != nil || !os.SameFile(info, verifiedInfo) {
			if errVerify != nil {
				return nil, fmt.Errorf("verify plugin cleanup candidate %s: %w", file.ID, errVerify)
			}
			return nil, fmt.Errorf("plugin cleanup candidate changed while hashing: %s", file.Path)
		}
		file.digest = hex.EncodeToString(hash.Sum(nil))
		file.sourceInfo = info
	}
	return prepared, nil
}

func pluginFileSnapshotCurrentUnderRoot(root string, file pluginFile) (bool, error) {
	rootLock, errLock := pluginstore.LockRoot(root)
	if errLock != nil {
		return false, errLock
	}
	defer rootLock.Unlock()
	return pluginFileSnapshotCurrent(file)
}

func pluginFileSnapshotCurrent(file pluginFile) (bool, error) {
	if file.digest == "" {
		return true, nil
	}
	info, errInfo := os.Lstat(file.Path)
	if errInfo != nil {
		return false, errInfo
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return false, nil
	}
	if file.sourceInfo != nil && !os.SameFile(file.sourceInfo, info) {
		return false, nil
	}
	source, errOpen := os.Open(file.Path)
	if errOpen != nil {
		return false, errOpen
	}
	defer func() { _ = source.Close() }()
	hash := sha256.New()
	if _, errCopy := io.Copy(hash, source); errCopy != nil {
		return false, errCopy
	}
	return hex.EncodeToString(hash.Sum(nil)) == file.digest, nil
}
