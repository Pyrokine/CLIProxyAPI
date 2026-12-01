// Package watcher implements auth update dispatching and queue management.
// It batches, deduplicates, and delivers auth updates to registered consumers.
package watcher

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/runtime/geminicli"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/watcher/synthesizer"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

var snapshotCoreAuthsFunc = snapshotCoreAuths

func (w *Watcher) setAuthUpdateQueue(queue chan<- AuthUpdate) {
	w.clientsMutex.Lock()
	defer w.clientsMutex.Unlock()
	w.authQueue = queue
	if w.dispatchCond == nil {
		w.dispatchCond = sync.NewCond(&w.dispatchMu)
	}
	if w.dispatchCancel != nil {
		w.dispatchCancel()
		if w.dispatchCond != nil {
			w.dispatchMu.Lock()
			w.dispatchCond.Broadcast()
			w.dispatchMu.Unlock()
		}
		w.dispatchCancel = nil
	}
	if queue != nil {
		ctx, cancel := context.WithCancel(context.Background())
		w.dispatchCancel = cancel
		go w.dispatchLoop(ctx)
	}
}

func (w *Watcher) dispatchRuntimeAuthUpdate(update AuthUpdate) bool {
	if w == nil {
		return false
	}
	w.clientsMutex.Lock()
	if w.runtimeAuths == nil {
		w.runtimeAuths = make(map[string]*coreauth.Auth)
	}
	switch update.Action {
	case AuthUpdateActionAdd, AuthUpdateActionModify:
		if update.Auth != nil && update.Auth.ID != "" {
			clone := update.Auth.Clone()
			w.runtimeAuths[clone.ID] = clone
			if w.currentAuths == nil {
				w.currentAuths = make(map[string]*coreauth.Auth)
			}
			w.currentAuths[clone.ID] = clone.Clone()
		}
	case AuthUpdateActionDelete:
		id := update.ID
		if id == "" && update.Auth != nil {
			id = update.Auth.ID
		}
		if id != "" {
			delete(w.runtimeAuths, id)
			if w.currentAuths != nil {
				delete(w.currentAuths, id)
			}
		}
	}
	updates := []AuthUpdate{update}
	w.stampAuthUpdatesLocked(updates)
	w.clientsMutex.Unlock()
	if w.getAuthQueue() == nil {
		return false
	}
	w.dispatchAuthUpdates(updates)
	return true
}

func (w *Watcher) dispatchPersistedAuthUpdateWithRevision(update *AuthUpdate) (bool, uint64) {
	if w == nil || update == nil || update.Auth == nil || strings.TrimSpace(update.Auth.ID) == "" {
		return false, 0
	}
	path := FileAuthPath(update.Auth)
	if path == "" {
		return false, 0
	}

	clone := update.Auth.Clone()
	w.clientsMutex.Lock()
	if w.stopped.Load() || w.authDir != "" && !w.inAuthDirectory(path, w.authDir) {
		w.clientsMutex.Unlock()
		return false, 0
	}
	w.rememberFileAuthLocked(path, clone)
	if w.currentAuths == nil {
		w.currentAuths = make(map[string]*coreauth.Auth)
	}
	w.currentAuths[clone.ID] = clone
	if update.ID == "" {
		update.ID = clone.ID
	}
	updateCopy := *update
	updateCopy.Auth = clone.Clone()
	updates := []AuthUpdate{updateCopy}
	w.stampAuthUpdatesLocked(updates)
	revision := updates[0].revision
	update.revision = revision
	w.clientsMutex.Unlock()

	if w.getAuthQueue() == nil {
		return false, revision
	}
	w.dispatchAuthUpdates(updates)
	return true, revision
}

func (w *Watcher) rememberFileAuthLocked(path string, auth *coreauth.Auth) {
	normalized := w.normalizedFilePath(path)
	if normalized == "" {
		return
	}
	if w.fileAuthsByPath == nil {
		w.fileAuthsByPath = make(map[string]map[string]*coreauth.Auth)
	}
	if w.fileAuthsByPath[normalized] == nil {
		w.fileAuthsByPath[normalized] = make(map[string]*coreauth.Auth)
	}
	w.fileAuthsByPath[normalized][auth.ID] = nil
	version := coreauth.PersistedVersion{Path: path}
	digest := auth.Attributes[coreauth.PersistedSHA256Attribute]
	if len(digest) != hex.EncodedLen(len(version.SHA256)) {
		return
	}
	if _, err := hex.Decode(version.SHA256[:], []byte(digest)); err != nil {
		return
	}
	if previous, ok := w.lastAuthVersions[normalized]; ok && previous.SHA256 != version.SHA256 {
		delete(w.lastAuthHashes, normalized)
	}
	if w.lastAuthVersions == nil {
		w.lastAuthVersions = make(map[string]coreauth.PersistedVersion)
	}
	w.lastAuthVersions[normalized] = version
}

// RetainFileAuth keeps the source discoverable after the consumer defers a file delete.
func (w *Watcher) RetainFileAuth(update AuthUpdate, auth *coreauth.Auth) {
	if !SameAuthFile(update.FileDeletePath, FileAuthPath(auth)) {
		return
	}
	w.clientsMutex.Lock()
	defer w.clientsMutex.Unlock()
	if w.stopped.Load() || w.authRevisions[update.ID] != update.revision ||
		!w.inAuthDirectory(update.FileDeletePath, w.authDir) || w.currentAuths[update.ID] != nil {
		return
	}
	if w.currentAuths == nil {
		w.currentAuths = make(map[string]*coreauth.Auth)
	}
	w.currentAuths[update.ID] = auth.Clone()
	w.rememberFileAuthLocked(update.FileDeletePath, auth)
	path := w.normalizedFilePath(update.FileDeletePath)
	delete(w.lastAuthHashes, path)
	delete(w.lastRemoveTimes, path)
}

func (w *Watcher) refreshAuthState(force bool, affectedOAuthProviders ...string) {
	w.clientsMutex.Lock()
	w.activeAuthScans++
	cfg := w.config
	authDir := w.authDir
	parser := w.pluginAuthParser
	previousRevisions := maps.Clone(w.authRevisions)
	previousFiles := maps.Clone(w.fileObservations)
	w.clientsMutex.Unlock()

	auths, errSnapshot := snapshotCoreAuthsFunc(cfg, authDir, parser)
	incomplete, _ := errors.AsType[*synthesizer.AuthFileScanError](errSnapshot)
	w.clientsMutex.Lock()
	w.activeAuthScans--
	if cfg != w.config || authDir != w.authDir || w.stopped.Load() {
		w.clientsMutex.Unlock()
		log.Debug("discarding auth snapshot after watcher configuration change or stop")
		return
	}
	if errSnapshot != nil && incomplete == nil && w.currentAuths != nil {
		w.clientsMutex.Unlock()
		log.Errorf("failed to refresh auth snapshot; retaining current auth state: %v", errSnapshot)
		return
	}
	var uncertainPaths map[string]struct{}
	if incomplete != nil {
		log.WithError(incomplete).Warn("auth scan incomplete; retaining credentials for unreadable paths")
		uncertainPaths = make(map[string]struct{}, len(incomplete.Paths))
		for path := range incomplete.Paths {
			uncertainPaths[w.normalizedFilePath(path)] = struct{}{}
		}
	}
	normalizedDir := w.normalizedFilePath(authDir)
	uncertain := func(path string) bool {
		_, failed := uncertainPaths[path]
		return failed || (incomplete != nil && incomplete.Directory && pathWithinDirectory(path, normalizedDir))
	}
	observedAfterScanStart := func(auth *coreauth.Auth, path string) bool {
		return previousRevisions[auth.ID] != w.authRevisions[auth.ID] || previousFiles[path] != w.fileObservations[path]
	}
	for index, auth := range auths {
		if auth != nil && observedAfterScanStart(auth, w.normalizedCredentialPath(auth)) {
			auths[index] = nil
		}
	}
	for _, auth := range w.currentAuths {
		if auth != nil {
			path := w.normalizedCredentialPath(auth)
			if uncertain(path) || observedAfterScanStart(auth, path) {
				auths = append(auths, auth.Clone())
			}
		}
	}
	for _, auth := range w.runtimeAuths {
		if auth != nil {
			auths = append(auths, auth.Clone())
		}
	}
	updates := w.prepareAuthUpdatesLocked(
		auths, func(auth *coreauth.Auth) bool {
			_, affected := matchProvider(auth.Provider, affectedOAuthProviders)
			return (force || affected) && !uncertain(w.normalizedCredentialPath(auth))
		},
	)
	w.fileAuthsByPath = nil
	for _, auth := range w.currentAuths {
		w.rememberFileAuthLocked(FileAuthPath(auth), auth)
	}
	for path, version := range w.lastAuthVersions {
		if len(w.fileAuthsByPath[path]) != 0 || uncertain(path) || previousFiles[path] != w.fileObservations[path] {
			continue
		}
		if pathWithinDirectory(path, normalizedDir) {
			w.persistAuthDeletionAsync(
				fmt.Sprintf("Remove auth %s", filepath.Base(version.Path)), version.Path, authDir, version, true,
			)
		}
		delete(w.lastAuthVersions, path)
		delete(w.lastAuthHashes, path)
		delete(w.lastAuthContents, path)
	}
	w.clientsMutex.Unlock()
	w.dispatchAuthUpdates(updates)
}

func (w *Watcher) normalizedCredentialPath(auth *coreauth.Auth) string {
	return w.normalizedFilePath(FileAuthPath(auth))
}

func (w *Watcher) prepareAuthUpdatesLocked(auths []*coreauth.Auth, refresh func(*coreauth.Auth) bool) []AuthUpdate {
	newState := make(map[string]*coreauth.Auth, len(auths))
	for _, auth := range auths {
		if auth == nil || auth.ID == "" {
			continue
		}
		newState[auth.ID] = auth.Clone()
	}
	updates := make([]AuthUpdate, 0, len(newState)+len(w.currentAuths))
	for id, auth := range newState {
		if existing, ok := w.currentAuths[id]; !ok {
			updates = append(
				updates,
				AuthUpdate{
					Action:            AuthUpdateActionAdd,
					ID:                id,
					Auth:              auth.Clone(),
					AllowAuthRecreate: allowAuthRecreateForUpdate(auth),
				},
			)
		} else if !authEqual(existing, auth) || (refresh != nil && refresh(auth)) {
			updates = append(
				updates,
				AuthUpdate{
					Action:            AuthUpdateActionModify,
					ID:                id,
					Auth:              auth.Clone(),
					AllowAuthRecreate: allowAuthRecreateForUpdate(auth),
				},
			)
		}
	}
	for id, auth := range w.currentAuths {
		if _, ok := newState[id]; !ok {
			updates = append(
				updates, AuthUpdate{Action: AuthUpdateActionDelete, ID: id, FileDeletePath: FileAuthPath(auth)},
			)
		}
	}
	w.currentAuths = newState
	w.stampAuthUpdatesLocked(updates)
	if w.authQueue == nil {
		return nil
	}
	return updates
}

// stampAuthUpdatesLocked records revisions even when no consumer is attached.
func (w *Watcher) stampAuthUpdatesLocked(updates []AuthUpdate) {
	if len(updates) == 0 {
		return
	}
	if w.authRevisions == nil {
		w.authRevisions = make(map[string]uint64)
	}
	for index := range updates {
		update := &updates[index]
		if update.ID == "" && update.Auth != nil {
			update.ID = update.Auth.ID
		}
		if update.ID == "" {
			continue
		}
		w.authRevisions[update.ID]++
		update.revision = w.authRevisions[update.ID]
	}
}

func (w *Watcher) dispatchAuthUpdates(updates []AuthUpdate) {
	if len(updates) == 0 {
		return
	}
	w.clientsMutex.RLock()
	defer w.clientsMutex.RUnlock()
	if w.authQueue == nil {
		return
	}
	baseTS := time.Now().UnixNano()
	w.dispatchMu.Lock()
	if w.pendingUpdates == nil {
		w.pendingUpdates = make(map[string]AuthUpdate)
	}
	for idx, update := range updates {
		if update.revision != 0 && update.revision < w.authRevisions[update.ID] {
			continue
		}
		key := w.authUpdateKey(update, baseTS+int64(idx))
		if _, exists := w.pendingUpdates[key]; !exists {
			w.pendingOrder = append(w.pendingOrder, key)
		}
		w.pendingUpdates[key] = update
	}
	if w.dispatchCond != nil {
		w.dispatchCond.Signal()
	}
	w.dispatchMu.Unlock()
}

func (w *Watcher) authUpdateKey(update AuthUpdate, ts int64) string {
	if update.ID != "" {
		return update.ID
	}
	return fmt.Sprintf("%s:%d", update.Action, ts)
}

func (w *Watcher) dispatchLoop(ctx context.Context) {
	for {
		batch, ok := w.nextPendingBatch(ctx)
		if !ok {
			return
		}
		queue := w.getAuthQueue()
		if queue == nil {
			if ctx.Err() != nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
			continue
		}
		for _, update := range batch {
			select {
			case queue <- update:
			case <-ctx.Done():
				return
			}
		}
	}
}

func (w *Watcher) nextPendingBatch(ctx context.Context) ([]AuthUpdate, bool) {
	w.dispatchMu.Lock()
	defer w.dispatchMu.Unlock()
	for len(w.pendingOrder) == 0 {
		if ctx.Err() != nil {
			return nil, false
		}
		w.dispatchCond.Wait()
		if ctx.Err() != nil {
			return nil, false
		}
	}
	batch := make([]AuthUpdate, 0, len(w.pendingOrder))
	for _, key := range w.pendingOrder {
		batch = append(batch, w.pendingUpdates[key])
		delete(w.pendingUpdates, key)
	}
	w.pendingOrder = w.pendingOrder[:0]
	return batch, true
}

func (w *Watcher) getAuthQueue() chan<- AuthUpdate {
	w.clientsMutex.RLock()
	defer w.clientsMutex.RUnlock()
	return w.authQueue
}

func (w *Watcher) stopDispatch() {
	if w.dispatchCancel != nil {
		w.dispatchCancel()
		w.dispatchCancel = nil
	}
	w.dispatchMu.Lock()
	w.pendingOrder = nil
	w.pendingUpdates = nil
	if w.dispatchCond != nil {
		w.dispatchCond.Broadcast()
	}
	w.dispatchMu.Unlock()
	w.clientsMutex.Lock()
	w.authQueue = nil
	w.clientsMutex.Unlock()
}

func authEqual(a, b *coreauth.Auth) bool {
	return reflect.DeepEqual(normalizeAuth(a), normalizeAuth(b)) && geminiRuntimeEqual(a, b)
}

func geminiRuntimeEqual(a, b *coreauth.Auth) bool {
	sharedA := geminicli.ResolveSharedCredential(runtimeValue(a))
	sharedB := geminicli.ResolveSharedCredential(runtimeValue(b))
	if sharedA == nil || sharedB == nil {
		return sharedA == sharedB
	}
	if sharedA.PrimaryID() != sharedB.PrimaryID() || sharedA.Email() != sharedB.Email() ||
		!reflect.DeepEqual(sharedA.ProjectIDs(), sharedB.ProjectIDs()) ||
		!reflect.DeepEqual(sharedA.MetadataSnapshot(), sharedB.MetadataSnapshot()) {
		return false
	}
	virtualA, virtualAOK := runtimeValue(a).(*geminicli.VirtualCredential)
	virtualB, virtualBOK := runtimeValue(b).(*geminicli.VirtualCredential)
	return virtualAOK == virtualBOK && (!virtualAOK || virtualA.ProjectID == virtualB.ProjectID)
}

func runtimeValue(auth *coreauth.Auth) any {
	if auth == nil {
		return nil
	}
	return auth.Runtime
}

func allowAuthRecreateForUpdate(auth *coreauth.Auth) bool {
	if auth == nil || auth.Attributes == nil {
		return true
	}
	return FileAuthPath(auth) != "" || !strings.EqualFold(strings.TrimSpace(auth.Attributes["runtime_only"]), "true")
}

func normalizeAuth(a *coreauth.Auth) *coreauth.Auth {
	if a == nil {
		return nil
	}
	clone := a.Clone()
	clone.CreatedAt = time.Time{}
	clone.UpdatedAt = time.Time{}
	clone.LastRefreshedAt = time.Time{}
	clone.NextRefreshAfter = time.Time{}
	clone.Runtime = nil
	clone.Quota.NextRecoverAt = time.Time{}
	delete(clone.Attributes, coreauth.PersistedReadAtAttribute)
	return clone
}

func snapshotCoreAuths(
	cfg *config.Config,
	authDir string,
	parser synthesizer.PluginAuthParser,
) ([]*coreauth.Auth, error) {
	ctx := &synthesizer.SynthesisContext{
		Config:            cfg,
		AuthDir:           authDir,
		Now:               time.Now(),
		IDGenerator:       synthesizer.NewStableIDGenerator(),
		PluginAuthParser:  parser,
		StrictFileParsing: true,
		ReadFile: func(path string) ([]byte, error) {
			data, _, err := readAuthFile(path, authDir)
			return data, err
		},
	}

	out, errConfig := synthesizer.NewConfigSynthesizer().Synthesize(ctx)
	fileAuths, errFiles := synthesizer.NewFileSynthesizer().Scan(ctx)
	out = append(out, fileAuths...)
	if errConfig != nil {
		errSnapshot := fmt.Errorf("synthesize config auths: %w", errConfig)
		if errFiles != nil {
			return out, errors.Join(errSnapshot, errFiles)
		}
		return out, errSnapshot
	}
	if errFiles != nil {
		return out, errFiles
	}
	return out, nil
}
