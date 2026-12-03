// Package watcher implements fsnotify event handling for config and auth file changes.
// It normalizes paths, debounces noisy events, and triggers reload/update logic.
package watcher

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"
	log "github.com/sirupsen/logrus"
)

func matchProvider(provider string, targets []string) (string, bool) {
	p := strings.ToLower(strings.TrimSpace(provider))
	for _, t := range targets {
		if strings.EqualFold(p, strings.TrimSpace(t)) {
			return p, true
		}
	}
	return p, false
}

func (w *Watcher) start(ctx context.Context) error {
	if _, errStatConfig := os.Stat(w.configPath); errStatConfig != nil {
		log.Errorf("failed to watch config file %s: %v", w.configPath, errStatConfig)
		return errStatConfig
	}

	configDir := filepath.Dir(w.configPath)
	if errAddConfigDir := w.watcher.Add(configDir); errAddConfigDir != nil {
		log.Errorf("failed to watch config directory %s: %v", configDir, errAddConfigDir)
		return errAddConfigDir
	}
	log.Debugf("watching config directory: %s", configDir)

	if w.normalizedFilePath(configDir) != w.normalizedFilePath(w.authDir) {
		if errAddAuthDir := w.watcher.Add(w.authDir); errAddAuthDir != nil {
			_ = w.watcher.Remove(configDir)
			log.Errorf("failed to watch auth directory %s: %v", w.authDir, errAddAuthDir)
			return errAddAuthDir
		}
		log.Debugf("watching auth directory: %s", w.authDir)
	}
	w.refreshConfigFileWatch()

	go w.processEvents(ctx)

	w.reloadClients(true, nil, false)
	return nil
}

// The parent directory detects replacement; the file watch detects writes through links and mounts.
func (w *Watcher) refreshConfigFileWatch() {
	if w.watcher == nil {
		return
	}
	path, err := filepath.EvalSymlinks(w.configPath)
	if err == nil {
		path, err = filepath.Abs(path)
	}
	var info os.FileInfo
	if err == nil {
		info, err = os.Stat(path)
	}
	if err == nil && path == w.configWatchPath && w.configWatchInfo != nil && os.SameFile(w.configWatchInfo, info) {
		return
	}
	if w.configWatchPath != "" {
		_ = w.watcher.Remove(w.configWatchPath)
		w.configWatchPath, w.configWatchInfo = "", nil
	}
	if err != nil {
		return
	}
	if err = w.watcher.Add(path); err != nil {
		log.WithError(err).Warnf("could not watch config file %s; watching its directory", w.configPath)
		return
	}
	w.configWatchPath, w.configWatchInfo = path, info
}

func (w *Watcher) processEvents(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-w.watcher.Events:
			if !ok {
				return
			}
			w.handleEvent(event)
		case errWatch, ok := <-w.watcher.Errors:
			if !ok {
				return
			}
			log.Errorf("file watcher error: %v", errWatch)
		}
	}
}

func (w *Watcher) handleEvent(event fsnotify.Event) {
	if w.stopped.Load() {
		return
	}
	// Filter only relevant events: config file or auth-dir JSON files.
	configOps := fsnotify.Write | fsnotify.Create | fsnotify.Rename | fsnotify.Remove
	normalizedName := w.normalizedFilePath(event.Name)
	normalizedConfigPath := w.normalizedFilePath(w.configPath)
	watchedPath := w.normalizedFilePath(w.configWatchPath)
	isConfigEvent := normalizedName != "" && event.Op&configOps != 0 &&
		(normalizedName == normalizedConfigPath || normalizedName == watchedPath)
	if !isConfigEvent && event.Op&configOps != 0 && normalizedConfigPath != "" &&
		w.configWatchInfo != nil && filepath.Dir(normalizedName) == filepath.Dir(normalizedConfigPath) {
		if watchedPath != normalizedConfigPath {
			// A relative symlink can change target when a sibling link is replaced.
			info, err := os.Stat(w.configPath)
			isConfigEvent = err == nil && !os.SameFile(w.configWatchInfo, info)
		} else if strings.EqualFold(filepath.Base(normalizedName), filepath.Base(normalizedConfigPath)) {
			info, err := os.Stat(event.Name)
			isConfigEvent = err == nil && os.SameFile(w.configWatchInfo, info)
		}
	}
	w.clientsMutex.RLock()
	authDir := w.authDir
	w.clientsMutex.RUnlock()
	normalizedAuthDir := w.normalizedFilePath(authDir)
	authOps := fsnotify.Create | fsnotify.Write | fsnotify.Remove | fsnotify.Rename
	isAuthJSON := pathWithinDirectory(normalizedName, normalizedAuthDir) &&
		strings.EqualFold(filepath.Ext(normalizedName), ".json") && event.Op&authOps != 0
	if !isConfigEvent && !isAuthJSON {
		// Ignore unrelated files (e.g., cookie snapshots *.cookie) and other noise.
		return
	}

	now := time.Now()
	log.Debugf("file system event detected: %s %s", event.Op.String(), event.Name)

	// Handle config file changes
	if isConfigEvent {
		w.refreshConfigFileWatch()
		if event.Op&(fsnotify.Remove|fsnotify.Rename) != 0 && w.configWatchPath == "" {
			if _, err := os.Stat(w.configPath); err != nil {
				return
			}
		}
		log.Debugf(
			"config file change details - operation: %s, timestamp: %s", event.Op.String(),
			now.Format("2006-01-02 15:04:05.000"),
		)
		w.scheduleConfigReload()
		return
	}

	// Handle auth directory changes incrementally (.json only)
	w.observeAuthFile(event.Name)
	if event.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
		if w.shouldDebounceRemove(normalizedName, now) {
			log.Debugf("debouncing remove event for %s", filepath.Base(event.Name))
			return
		}
		// Atomic replace on some platforms may surface as Rename (or Remove) before the new file is ready.
		// Wait briefly; if the path exists again, treat as an update instead of removal.
		time.Sleep(replaceCheckDelay)
		_, statErr := os.Lstat(event.Name)
		if os.IsNotExist(statErr) && w.isKnownAuthFile(event.Name) {
			for range 3 {
				time.Sleep(25 * time.Millisecond)
				if _, statErr = os.Lstat(event.Name); !os.IsNotExist(statErr) {
					break
				}
			}
		}
		if statErr == nil {
			w.clearRemoveRecord(normalizedName)
			if unchanged, errSame := w.authFileUnchanged(event.Name); errSame == nil && unchanged {
				log.Debugf("auth file unchanged (hash match), skipping reload: %s", filepath.Base(event.Name))
				return
			}
			log.Infof(
				"auth file changed (%s): %s, processing incrementally", event.Op.String(), filepath.Base(event.Name),
			)
			w.addOrUpdateClient(event.Name)
			return
		}
		if !os.IsNotExist(statErr) {
			log.WithError(statErr).Warnf("auth file removal not confirmed: %s", filepath.Base(event.Name))
			return
		}
		if !w.isKnownAuthFile(event.Name) {
			log.Debugf("ignoring remove for unknown auth file: %s", filepath.Base(event.Name))
			return
		}
		log.Infof("auth file changed (%s): %s, processing incrementally", event.Op.String(), filepath.Base(event.Name))
		w.removeClient(event.Name)
		return
	}
	if event.Op&(fsnotify.Create|fsnotify.Write) != 0 {
		w.clearRemoveRecord(normalizedName)
		if unchanged, errSame := w.authFileUnchanged(event.Name); errSame == nil && unchanged {
			log.Debugf("auth file unchanged (hash match), skipping reload: %s", filepath.Base(event.Name))
			return
		}
		log.Infof("auth file changed (%s): %s, processing incrementally", event.Op.String(), filepath.Base(event.Name))
		w.addOrUpdateClient(event.Name)
	}
}

// observeAuthFile invalidates scans even when deduplication suppresses an update.
func (w *Watcher) observeAuthFile(path string) {
	normalized := w.normalizedFilePath(path)
	if normalized == "" {
		return
	}
	w.clientsMutex.Lock()
	defer w.clientsMutex.Unlock()
	if w.fileObservations == nil {
		w.fileObservations = make(map[string]uint64)
	}
	w.fileObservations[normalized]++
	if w.activeAuthScans > 0 {
		if _, known := w.lastAuthHashes[normalized]; known {
			w.lastAuthHashes[normalized] = ""
		}
	}
}

func pathWithinDirectory(path, directory string) bool {
	if path == "" || directory == "" {
		return false
	}
	relative, errRelative := filepath.Rel(directory, path)
	if errRelative != nil || filepath.IsAbs(relative) || relative == "." || relative == ".." {
		return false
	}
	return !strings.HasPrefix(relative, ".."+string(filepath.Separator))
}

func (w *Watcher) authFileUnchanged(path string) (bool, error) {
	data, errRead := os.ReadFile(path)
	if errRead != nil {
		return false, errRead
	}
	if len(data) == 0 {
		return false, nil
	}
	sum := sha256.Sum256(data)
	curHash := hex.EncodeToString(sum[:])

	normalized := w.normalizedFilePath(path)
	w.clientsMutex.RLock()
	prevHash, ok := w.lastAuthHashes[normalized]
	w.clientsMutex.RUnlock()
	if ok && prevHash == curHash {
		return true, nil
	}
	return false, nil
}

func (w *Watcher) isKnownAuthFile(path string) bool {
	normalized := w.normalizedFilePath(path)
	w.clientsMutex.RLock()
	defer w.clientsMutex.RUnlock()
	_, ok := w.lastAuthHashes[normalized]
	return ok || len(w.fileAuthsByPath[normalized]) > 0
}

func (w *Watcher) normalizeAuthPath(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return ""
	}
	cleaned := filepath.Clean(trimmed)
	if runtime.GOOS == "windows" {
		cleaned = strings.TrimPrefix(cleaned, `\\?\`)
		cleaned = strings.ToLower(cleaned)
	}
	return cleaned
}

func (w *Watcher) shouldDebounceRemove(normalizedPath string, now time.Time) bool {
	if normalizedPath == "" {
		return false
	}
	w.clientsMutex.RLock()
	last, ok := w.lastRemoveTimes[normalizedPath]
	w.clientsMutex.RUnlock()
	return ok && now.Sub(last) < authRemoveDebounceWindow
}

func (w *Watcher) clearRemoveRecord(normalizedPath string) {
	if normalizedPath == "" {
		return
	}
	w.clientsMutex.Lock()
	delete(w.lastRemoveTimes, normalizedPath)
	w.clientsMutex.Unlock()
}

func (w *Watcher) recordRemove(normalizedPath string, now time.Time) {
	if normalizedPath == "" {
		return
	}
	w.clientsMutex.Lock()
	if w.lastRemoveTimes == nil {
		w.lastRemoveTimes = make(map[string]time.Time)
	}
	w.lastRemoveTimes[normalizedPath] = now
	if len(w.lastRemoveTimes) > 128 {
		cutoff := now.Add(-2 * authRemoveDebounceWindow)
		for path, recordedAt := range w.lastRemoveTimes {
			if recordedAt.Before(cutoff) {
				delete(w.lastRemoveTimes, path)
			}
		}
	}
	w.clientsMutex.Unlock()
}
