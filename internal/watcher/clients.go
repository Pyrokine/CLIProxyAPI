// Package watcher implements watcher client lifecycle logic and persistence helpers.
// It reloads clients, handles incremental auth file changes, and persists updates when supported.
package watcher

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"time"

	authfile "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/watcher/diff"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/watcher/synthesizer"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

func (w *Watcher) reloadClients(rescanAuth bool, affectedOAuthProviders []string, forceAuthRefresh bool) bool {
	w.clientsMutex.RLock()
	cfg := w.config
	w.clientsMutex.RUnlock()

	if w.stopped.Load() {
		return false
	}
	if cfg != nil && w.reloadCallback != nil {
		log.Debugf("triggering server update callback before auth refresh")
		if !w.reloadCallback(cfg) {
			log.Errorf("server update callback rejected config reload; skipping auth refresh")
			return false
		}
	}
	return w.reloadClientsWithConfig(cfg, rescanAuth, affectedOAuthProviders, forceAuthRefresh)
}

func (w *Watcher) reloadClientsWithConfig(
	cfg *config.Config,
	rescanAuth bool,
	affectedOAuthProviders []string,
	forceAuthRefresh bool,
) bool {
	log.Debugf("starting full client load process")

	if cfg == nil {
		log.Error("config is nil, cannot reload clients")
		return false
	}

	if len(affectedOAuthProviders) > 0 {
		log.Debugf("applying oauth-excluded-models to providers %v", affectedOAuthProviders)
	}

	geminiAPIKeyCount, vertexCompatAPIKeyCount, claudeAPIKeyCount, codexAPIKeyCount, xaiAPIKeyCount,
		metaAPIKeyCount, openAICompatCount := BuildAPIKeyClients(
		cfg,
	)
	totalAPIKeyClients := geminiAPIKeyCount +
		vertexCompatAPIKeyCount +
		claudeAPIKeyCount +
		codexAPIKeyCount +
		xaiAPIKeyCount +
		metaAPIKeyCount +
		openAICompatCount
	log.Debugf("loaded %d API key clients", totalAPIKeyClients)

	var authFileCount int
	if rescanAuth {
		authFileCount = w.loadFileClients(cfg)
		log.Debugf("loaded %d file-based clients", authFileCount)
	} else {
		w.clientsMutex.RLock()
		authFileCount = len(w.lastAuthHashes)
		w.clientsMutex.RUnlock()
		log.Debugf("skipping auth directory rescan; retaining %d existing auth files", authFileCount)
	}

	if rescanAuth {
		w.authRescanMu.Lock()
		w.clientsMutex.Lock()
		w.lastAuthHashes = make(map[string]string)
		if w.lastAuthVersions == nil {
			w.lastAuthVersions = make(map[string]coreauth.PersistedVersion)
		}
		cacheAuthContents := log.IsLevelEnabled(log.DebugLevel)
		if cacheAuthContents {
			w.lastAuthContents = make(map[string]*coreauth.Auth)
		} else {
			w.lastAuthContents = nil
		}
		if resolvedAuthDir, errResolveAuthDir := util.ResolveAuthDir(cfg.AuthDir); errResolveAuthDir != nil {
			log.Errorf("failed to resolve auth directory for hash cache: %v", errResolveAuthDir)
		} else if resolvedAuthDir != "" {
			_ = filepath.Walk(
				resolvedAuthDir, func(path string, info fs.FileInfo, err error) error {
					if err != nil {
						return nil
					}
					if !info.IsDir() && strings.HasSuffix(strings.ToLower(info.Name()), ".json") {
						if data, _, errReadFile := readAuthFile(
							path, resolvedAuthDir,
						); errReadFile == nil && len(data) > 0 {
							sum := sha256.Sum256(data)
							normalizedPath := w.normalizeAuthPath(path)
							w.lastAuthHashes[normalizedPath] = hex.EncodeToString(sum[:])
							if digest, errDigest := coreauth.DigestPersistedJSON(data); errDigest == nil {
								w.lastAuthVersions[normalizedPath] = coreauth.PersistedVersion{
									Path: path, SHA256: digest,
								}
							} else {
								log.WithError(errDigest).Warnf(
									"failed to capture auth version for %s", filepath.Base(path),
								)
							}
							if cacheAuthContents {
								var auth coreauth.Auth
								if errParse := json.Unmarshal(data, &auth); errParse == nil {
									w.lastAuthContents[normalizedPath] = &auth
								}
							}
						}
					}
					return nil
				},
			)
		}
		w.clientsMutex.Unlock()
		w.authRescanMu.Unlock()
	}

	totalNewClients := authFileCount +
		geminiAPIKeyCount +
		vertexCompatAPIKeyCount +
		claudeAPIKeyCount +
		codexAPIKeyCount +
		xaiAPIKeyCount +
		metaAPIKeyCount +
		openAICompatCount

	w.refreshAuthState(forceAuthRefresh, affectedOAuthProviders...)
	w.notifyUsageRefresh()

	log.Infof(
		"full client load complete - %d clients (%d auth files + %d Gemini API "+
			"keys + %d Vertex API keys + %d Claude API keys + %d Codex keys + %d xA"+
			"I keys + %d Meta API keys + %d OpenAI-compat)",
		totalNewClients,
		authFileCount,
		geminiAPIKeyCount,
		vertexCompatAPIKeyCount,
		claudeAPIKeyCount,
		codexAPIKeyCount,
		xaiAPIKeyCount,
		metaAPIKeyCount,
		openAICompatCount,
	)
	return true
}

func (w *Watcher) addOrUpdateClient(path string) {
	w.syncAuthFile(context.Background(), path, AuthUpdate{})
}

// RereadDiscardedAuth retries a still-current file observation once, using fresh bytes.
func (w *Watcher) RereadDiscardedAuth(ctx context.Context, update AuthUpdate) {
	if update.FileReread || update.revision == 0 || update.Auth == nil ||
		update.Auth.Attributes[coreauth.PersistedSHA256Attribute] == "" {
		return
	}
	w.syncAuthFile(ctx, FileAuthPath(update.Auth), update)
}

func (w *Watcher) syncAuthFile(ctx context.Context, path string, rejected AuthUpdate) {
	if path == "" || ctx.Err() != nil || w.stopped.Load() {
		return
	}
	path, errPath := filepath.Abs(path)
	if errPath != nil {
		log.WithError(errPath).Warn("failed to resolve auth file path")
		return
	}
	normalized := w.normalizeAuthPath(path)
	w.clientsMutex.RLock()
	cfg, authDir, parser := w.config, w.authDir, w.pluginAuthParser
	retry := rejected.revision != 0
	current := !retry || w.authRevisions[rejected.ID] == rejected.revision
	w.clientsMutex.RUnlock()
	if !current || !w.inAuthDirectory(path, authDir) {
		return
	}
	if cfg == nil {
		log.Error("config is nil, cannot add or update client")
		return
	}
	if !retry {
		w.observeAuthFile(path)
	}
	unlockFile := authfile.LockFileMutation(path)
	readAt := time.Now()
	data, observed, errRead := readAuthFile(path, authDir)
	unlockFile()
	if errRead != nil {
		log.Errorf("failed to read auth file %s: %v", filepath.Base(path), errRead)
		return
	}
	if len(data) == 0 {
		log.Debugf("ignoring empty auth file: %s", filepath.Base(path))
		return
	}

	curHash := hex.EncodeToString(observed.hash[:])

	// Parse new auth content for diff comparison
	var newAuth coreauth.Auth
	if errParse := json.Unmarshal(data, &newAuth); errParse != nil {
		log.Errorf("failed to parse auth file %s: %v", filepath.Base(path), errParse)
		return
	}
	persistedDigest, errDigest := coreauth.DigestPersistedJSON(data)
	if errDigest != nil {
		log.Errorf("failed to capture auth version for %s: %v", filepath.Base(path), errDigest)
		return
	}

	absoluteDir, errDir := filepath.Abs(authDir)
	if errDir != nil {
		log.WithError(errDir).Warn("failed to resolve auth directory")
		return
	}
	synthesisContext := &synthesizer.SynthesisContext{
		Config:            cfg,
		AuthDir:           absoluteDir,
		Now:               readAt,
		IDGenerator:       synthesizer.NewStableIDGenerator(),
		PluginAuthParser:  parser,
		Context:           ctx,
		StrictFileParsing: true,
	}
	generated, errSynthesize := synthesizer.SynthesizeAuthFile(synthesisContext, path, data)
	if errSynthesize != nil {
		log.Errorf("failed to synthesize auth file %s: %v", filepath.Base(path), errSynthesize)
		return
	}
	newByID := authSliceToMap(generated)

	unlockFile = authfile.LockFileMutation(path)
	defer unlockFile()
	w.authRescanMu.Lock()
	defer w.authRescanMu.Unlock()
	_, latest, errCurrent := readAuthFile(path, authDir)
	if errCurrent != nil || !observed.matches(latest) {
		log.Debugf("auth file changed again before publication, skipping stale update: %s", filepath.Base(path))
		return
	}
	currentVersion := coreauth.PersistedVersion{Path: path, SHA256: persistedDigest}

	w.clientsMutex.Lock()
	if w.config != cfg || w.authDir != authDir || w.stopped.Load() || ctx.Err() != nil ||
		retry && w.authRevisions[rejected.ID] != rejected.revision {
		w.clientsMutex.Unlock()
		log.Debugf(
			"auth configuration changed before publication, skipping stale update: %s",
			filepath.Base(path),
		)
		return
	}
	if w.fileAuthsByPath == nil {
		w.fileAuthsByPath = make(map[string]map[string]*coreauth.Auth)
	}
	if prev, ok := w.lastAuthHashes[normalized]; !retry && ok && prev == curHash {
		log.Debugf("auth file unchanged (hash match), skipping reload: %s", filepath.Base(path))
		w.clientsMutex.Unlock()
		return
	}

	cacheAuthContents := log.IsLevelEnabled(log.DebugLevel)
	var oldAuth *coreauth.Auth
	if cacheAuthContents && w.lastAuthContents != nil {
		oldAuth = w.lastAuthContents[normalized]
	}
	if cacheAuthContents {
		if changes := diff.BuildAuthChangeDetails(oldAuth, &newAuth); len(changes) > 0 {
			log.Debugf("auth field changes for %s:", filepath.Base(path))
			for _, c := range changes {
				log.Debugf("  %s", c)
			}
		}
	}

	w.lastAuthHashes[normalized] = curHash
	if w.lastAuthVersions == nil {
		w.lastAuthVersions = make(map[string]coreauth.PersistedVersion)
	}
	w.lastAuthVersions[normalized] = currentVersion
	if cacheAuthContents {
		if w.lastAuthContents == nil {
			w.lastAuthContents = make(map[string]*coreauth.Auth)
		}
		w.lastAuthContents[normalized] = &newAuth
	}

	oldByID := w.fileAuthsByPath[normalized]
	w.fileAuthsByPath[normalized] = authIDSet(newByID)
	updates := w.computePerPathUpdatesLocked(oldByID, newByID, path, rejected.ID)
	for i := range updates {
		updates[i].FileReread = retry
	}
	queue := w.authQueue
	w.clientsMutex.Unlock()

	if queue == nil && w.reloadCallback != nil {
		log.Debugf("triggering server update callback after add/update")
		w.triggerServerUpdate(cfg)
	}
	if !retry {
		w.persistAuthVersionAsync(fmt.Sprintf("Sync auth %s", filepath.Base(path)), path, currentVersion)
	}
	w.dispatchAuthUpdates(updates)
	w.notifyUsageRefresh()
}

func (w *Watcher) removeClient(path string) {
	path, errPath := filepath.Abs(path)
	if errPath != nil {
		log.WithError(errPath).Warn("failed to resolve removed auth path")
		return
	}
	w.observeAuthFile(path)
	unlockFile := authfile.LockFileMutation(path)
	defer unlockFile()
	w.authRescanMu.Lock()
	defer w.authRescanMu.Unlock()

	normalized := w.normalizeAuthPath(path)
	w.clientsMutex.Lock()
	cfg, authDir := w.config, w.authDir
	if w.stopped.Load() || !w.inAuthDirectory(path, authDir) {
		w.clientsMutex.Unlock()
		return
	}
	missing, errCheck := authFileMissing(path, authDir)
	if !missing {
		w.clientsMutex.Unlock()
		if errCheck != nil {
			log.WithError(errCheck).Warnf("auth file removal not confirmed: %s", filepath.Base(path))
		}
		return
	}
	oldByID := w.fileAuthsByPath[normalized]
	version, hasVersion := w.lastAuthVersions[normalized]
	delete(w.lastAuthHashes, normalized)
	delete(w.lastAuthVersions, normalized)
	delete(w.lastAuthContents, normalized)
	delete(w.fileAuthsByPath, normalized)

	updates := w.computePerPathUpdatesLocked(oldByID, nil, path, "")
	for i := range updates {
		updates[i].FileRemoved = true
	}
	queue := w.authQueue
	w.clientsMutex.Unlock()
	w.recordRemove(normalized, time.Now())

	if queue == nil && w.reloadCallback != nil {
		log.Debugf("triggering server update callback after removal")
		w.triggerServerUpdate(cfg)
	}
	w.persistAuthDeletionAsync(fmt.Sprintf("Remove auth %s", filepath.Base(path)), path, authDir, version, hasVersion)
	w.dispatchAuthUpdates(updates)
	w.notifyUsageRefresh()
}

func (w *Watcher) computePerPathUpdatesLocked(
	oldByID, newByID map[string]*coreauth.Auth,
	path, forceID string,
) []AuthUpdate {
	if w.currentAuths == nil {
		w.currentAuths = make(map[string]*coreauth.Auth)
	}
	updates := make([]AuthUpdate, 0, len(oldByID)+len(newByID))
	for id, newAuth := range newByID {
		existing, ok := w.currentAuths[id]
		if !ok {
			w.currentAuths[id] = newAuth.Clone()
			updates = append(
				updates,
				AuthUpdate{
					Action:            AuthUpdateActionAdd,
					ID:                id,
					Auth:              newAuth.Clone(),
					AllowAuthRecreate: allowAuthRecreateForUpdate(newAuth),
				},
			)
			continue
		}
		if id == forceID || !authEqual(existing, newAuth) {
			w.currentAuths[id] = newAuth.Clone()
			updates = append(
				updates,
				AuthUpdate{
					Action:            AuthUpdateActionModify,
					ID:                id,
					Auth:              newAuth.Clone(),
					AllowAuthRecreate: allowAuthRecreateForUpdate(newAuth),
				},
			)
		}
	}
	for id := range oldByID {
		if _, stillExists := newByID[id]; stillExists {
			continue
		}
		if current := w.currentAuths[id]; path != "" && current != nil && !SameAuthFile(path, FileAuthPath(current)) {
			continue
		}
		delete(w.currentAuths, id)
		updates = append(updates, AuthUpdate{Action: AuthUpdateActionDelete, ID: id, FileDeletePath: path})
	}
	w.stampAuthUpdatesLocked(updates)
	return updates
}

func authSliceToMap(auths []*coreauth.Auth) map[string]*coreauth.Auth {
	byID := make(map[string]*coreauth.Auth, len(auths))
	for _, a := range auths {
		if a == nil || strings.TrimSpace(a.ID) == "" {
			continue
		}
		byID[a.ID] = a
	}
	return byID
}

func authIDSet(auths map[string]*coreauth.Auth) map[string]*coreauth.Auth {
	set := make(map[string]*coreauth.Auth, len(auths))
	for id := range auths {
		set[id] = nil
	}
	return set
}

func (w *Watcher) loadFileClients(cfg *config.Config) int {
	authFileCount := 0
	successfulAuthCount := 0

	authDir, errResolveAuthDir := util.ResolveAuthDir(cfg.AuthDir)
	if errResolveAuthDir != nil {
		log.Errorf("failed to resolve auth directory: %v", errResolveAuthDir)
		return 0
	}
	if authDir == "" {
		return 0
	}

	errWalk := filepath.Walk(
		authDir, func(path string, info fs.FileInfo, err error) error {
			if err != nil {
				log.Debugf("error accessing path %s: %v", path, err)
				return err
			}
			if !info.IsDir() && strings.HasSuffix(strings.ToLower(info.Name()), ".json") {
				authFileCount++
				log.Debugf("processing auth file %d: %s", authFileCount, filepath.Base(path))
				if data, _, errRead := readAuthFile(path, authDir); errRead == nil && len(data) > 0 {
					successfulAuthCount++
				}
			}
			return nil
		},
	)

	if errWalk != nil {
		log.Errorf("error walking auth directory: %v", errWalk)
	}
	log.Debugf(
		"auth directory scan complete - found %d .json files, %d readable",
		authFileCount,
		successfulAuthCount,
	)
	return authFileCount
}

func BuildAPIKeyClients(cfg *config.Config) (int, int, int, int, int, int, int) {
	geminiAPIKeyCount := 0
	vertexCompatAPIKeyCount := 0
	claudeAPIKeyCount := 0
	codexAPIKeyCount := 0
	xaiAPIKeyCount := 0
	metaAPIKeyCount := 0
	openAICompatCount := 0

	if len(cfg.GeminiKey) > 0 {
		geminiAPIKeyCount += len(cfg.GeminiKey)
	}
	if len(cfg.InteractionsKey) > 0 {
		geminiAPIKeyCount += len(cfg.InteractionsKey)
	}
	if len(cfg.VertexCompatAPIKey) > 0 {
		vertexCompatAPIKeyCount += len(cfg.VertexCompatAPIKey)
	}
	if len(cfg.ClaudeKey) > 0 {
		claudeAPIKeyCount += len(cfg.ClaudeKey)
	}
	if len(cfg.CodexKey) > 0 {
		codexAPIKeyCount += len(cfg.CodexKey)
	}
	if len(cfg.XAIKey) > 0 {
		xaiAPIKeyCount += len(cfg.XAIKey)
	}
	if len(cfg.MetaKey) > 0 {
		metaAPIKeyCount += len(cfg.MetaKey)
	}
	if len(cfg.OpenAICompatibility) > 0 {
		for _, compatConfig := range cfg.OpenAICompatibility {
			if compatConfig.Disabled {
				continue
			}
			openAICompatCount += len(compatConfig.APIKeyEntries)
		}
	}
	return geminiAPIKeyCount, vertexCompatAPIKeyCount, claudeAPIKeyCount, codexAPIKeyCount, xaiAPIKeyCount,
		metaAPIKeyCount, openAICompatCount
}

func (w *Watcher) persistConfigAsync() {
	if w == nil || w.storePersister == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := w.storePersister.PersistConfig(ctx); err != nil {
			log.Errorf("failed to persist config change: %v", err)
		}
	}()
}

func (w *Watcher) persistAuthVersionAsync(
	message,
	path string,
	version coreauth.PersistedVersion,
) {
	if w == nil || w.storePersister == nil || strings.TrimSpace(path) == "" {
		return
	}
	go func() {
		unlockFile := authfile.LockFileMutation(path)
		defer unlockFile()
		currentVersion, errVersion := coreauth.ReadPersistedVersion(path)
		if errVersion != nil || currentVersion.SHA256 != version.SHA256 {
			log.Debugf("skipping stale auth persistence: %s", filepath.Base(path))
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if errPersist := w.storePersister.PersistAuthFiles(ctx, message, path); errPersist != nil {
			log.Errorf("failed to persist auth changes: %v", errPersist)
		}
	}()
}

func (w *Watcher) persistAuthAsync(message string, paths ...string) {
	if w == nil || w.storePersister == nil {
		return
	}
	filtered := make([]string, 0, len(paths))
	for _, p := range paths {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			filtered = append(filtered, trimmed)
		}
	}
	if len(filtered) == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := w.storePersister.PersistAuthFiles(ctx, message, filtered...); err != nil {
			log.Errorf("failed to persist auth changes: %v", err)
		}
	}()
}

func (w *Watcher) persistAuthDeletionAsync(
	message string,
	path string,
	authDir string,
	version coreauth.PersistedVersion,
	hasVersion bool,
) {
	if w == nil || w.storePersister == nil || strings.TrimSpace(path) == "" {
		return
	}
	go func() {
		unlockFile := authfile.LockFileMutation(path)
		defer unlockFile()
		if missing, err := authFileMissing(path, authDir); !missing {
			log.WithError(err).Debugf("skipping persistence of unconfirmed auth removal: %s", filepath.Base(path))
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if versionedStore, ok := w.storePersister.(coreauth.VersionedStore); ok {
			if !hasVersion {
				log.Errorf("cannot persist auth deletion without captured version: %s", filepath.Base(path))
				return
			}
			deleted, errDelete := versionedStore.DeleteIfVersion(ctx, path, version)
			if errDelete != nil {
				log.Errorf("failed to persist versioned auth deletion: %v", errDelete)
				return
			}
			if !deleted {
				log.Warnf("skipped stale auth deletion: %s", filepath.Base(path))
			}
			return
		}
		if errPersist := w.storePersister.PersistAuthFiles(ctx, message, path); errPersist != nil {
			log.Errorf("failed to persist auth changes: %v", errPersist)
		}
	}()
}

func (w *Watcher) stopServerUpdateTimer() {
	w.serverUpdateMu.Lock()
	defer w.serverUpdateMu.Unlock()
	if w.serverUpdateTimer != nil {
		w.serverUpdateTimer.Stop()
		w.serverUpdateTimer = nil
	}
	w.serverUpdatePend = false
}

func (w *Watcher) triggerServerUpdate(cfg *config.Config) {
	if w == nil || w.reloadCallback == nil || cfg == nil || w.stopped.Load() {
		return
	}

	now := time.Now()

	w.serverUpdateMu.Lock()
	if w.stopped.Load() {
		w.serverUpdateMu.Unlock()
		return
	}
	if w.serverUpdateLast.IsZero() || now.Sub(w.serverUpdateLast) >= serverUpdateDebounce {
		w.serverUpdateLast = now
		if w.serverUpdateTimer != nil {
			w.serverUpdateTimer.Stop()
			w.serverUpdateTimer = nil
		}
		w.serverUpdatePend = false
		w.serverUpdateMu.Unlock()
		w.reloadCallback(cfg)
		return
	}

	if w.serverUpdatePend {
		w.serverUpdateMu.Unlock()
		return
	}

	delay := max(serverUpdateDebounce-now.Sub(w.serverUpdateLast), 10*time.Millisecond)
	w.serverUpdatePend = true
	if w.serverUpdateTimer != nil {
		w.serverUpdateTimer.Stop()
		w.serverUpdateTimer = nil
	}
	var timer *time.Timer
	timer = time.AfterFunc(
		delay, func() {
			w.clientsMutex.RLock()
			latestCfg := w.config
			w.clientsMutex.RUnlock()

			w.serverUpdateMu.Lock()
			if w.serverUpdateTimer != timer || !w.serverUpdatePend || w.stopped.Load() {
				w.serverUpdateMu.Unlock()
				return
			}
			w.serverUpdateTimer = nil
			w.serverUpdatePend = false
			if latestCfg == nil || w.reloadCallback == nil {
				w.serverUpdateMu.Unlock()
				return
			}

			w.serverUpdateLast = time.Now()
			w.serverUpdateMu.Unlock()
			w.reloadCallback(latestCfg)
		},
	)
	w.serverUpdateTimer = timer
	w.serverUpdateMu.Unlock()
}
