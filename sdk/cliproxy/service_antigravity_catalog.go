package cliproxy

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	internalauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	log "github.com/sirupsen/logrus"
)

const antigravityCatalogMaxBytes = 8 << 20

type antigravityCatalogModel struct {
	*ModelInfo
	CatalogName                string              `json:"catalog_name,omitempty"`
	NativeCapabilities         *NativeCapabilities `json:"native_capabilities,omitempty"`
	MaxContextLength           int                 `json:"max_context_length,omitempty"`
	SupportConfigurationUpdate bool                `json:"configuration_update,omitempty"`
	ExplicitThinking           bool                `json:"explicit_thinking,omitempty"`
	ExplicitInputModalities    bool                `json:"explicit_input_modalities,omitempty"`
	IsCompat                   bool                `json:"is_compat,omitempty"`
	UserDefined                bool                `json:"user_defined,omitempty"`
}

type antigravityCatalogSnapshot struct {
	GrantScope    string                    `json:"grant_scope"`
	ClientVersion string                    `json:"client_version"`
	ObservedAt    time.Time                 `json:"observed_at"`
	Models        []antigravityCatalogModel `json:"models"`
}

func antigravityCatalogSnapshotTarget(
	cfg *config.Config,
	auth *coreauth.Auth,
	identity modelRefreshIdentity,
) (path, scope string) {
	if identity.provider != "antigravity" ||
		identity.tryPlugin || auth.Disabled || auth.Status == coreauth.StatusDisabled ||
		cfg.Home.Enabled || strings.TrimSpace(cfg.AuthDir) == "" || auth.AuthKind() != coreauth.AuthKindOAuth ||
		auth.AuthSourceKind() != coreauth.AuthSourceFile || coreauth.IsPluginVirtualAuth(auth) {
		return "", ""
	}
	scope = antigravityCatalogGrantScope(identity, auth)
	if scope == "" {
		return "", ""
	}
	name := fmt.Sprintf(".antigravity-catalog-v1-%x", sha256.Sum256([]byte(identity.authID)))
	return filepath.Join(cfg.AuthDir, name), scope
}

func readAntigravityCatalogSnapshot(path string) (antigravityCatalogSnapshot, error) {
	var snapshot antigravityCatalogSnapshot
	root, err := util.OpenOrCreateDirectoryRoot(filepath.Dir(path), 0o700)
	if err != nil {
		return snapshot, err
	}
	defer func() { _ = root.Close() }()
	name := filepath.Base(path)
	entry, err := root.Lstat(name)
	if err != nil {
		return snapshot, err
	}
	if !entry.Mode().IsRegular() || entry.Size() > antigravityCatalogMaxBytes {
		return snapshot, fmt.Errorf("invalid Antigravity catalog snapshot file")
	}
	file, err := root.Open(name)
	if err != nil {
		return snapshot, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return snapshot, err
	}
	if !os.SameFile(entry, info) {
		return snapshot, fmt.Errorf("the Antigravity catalog snapshot changed during open")
	}
	if err = util.SecurePrivateFile(file, false); err != nil {
		return snapshot, err
	}
	raw, err := io.ReadAll(io.LimitReader(file, antigravityCatalogMaxBytes+1))
	if err != nil {
		return snapshot, err
	}
	if len(raw) > antigravityCatalogMaxBytes {
		return snapshot, fmt.Errorf("the Antigravity catalog snapshot exceeds %d bytes", antigravityCatalogMaxBytes)
	}
	if err = json.Unmarshal(raw, &snapshot); err != nil {
		return antigravityCatalogSnapshot{}, err
	}
	return snapshot, nil
}

func loadAntigravityCatalogEntry(
	cfg *config.Config,
	auth *coreauth.Auth,
	identity modelRefreshIdentity,
	now time.Time,
) (modelRefreshCacheEntry, bool) {
	path, scope := antigravityCatalogSnapshotTarget(cfg, auth, identity)
	if path == "" {
		return modelRefreshCacheEntry{}, false
	}
	snapshot, err := readAntigravityCatalogSnapshot(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.WithError(err).WithField(
				"auth_id", identity.authID,
			).Warn("could not read saved Antigravity model catalog")
		}
		return modelRefreshCacheEntry{}, false
	}
	if snapshot.GrantScope != scope || snapshot.ClientVersion == "" || snapshot.ObservedAt.IsZero() ||
		snapshot.ObservedAt.After(
			now,
		) || !now.Before(snapshot.ObservedAt.Add(modelRefreshCacheTTL)) || snapshot.Models == nil {
		return modelRefreshCacheEntry{}, false
	}
	entry := modelRefreshCacheEntry{
		identity: identity, source: modelDiscoverySourceAntigravity, outcome: modelDiscoveryAuthoritativeNegative,
		observedAt: snapshot.ObservedAt,
	}
	entry.identity.catalogVersion = snapshot.ClientVersion
	if len(snapshot.Models) != 0 {
		entry.outcome = modelDiscoveryAuthoritativePositive
		entry.models = make([]*ModelInfo, 0, len(snapshot.Models))
	}
	for _, saved := range snapshot.Models {
		if saved.ModelInfo == nil || strings.TrimSpace(saved.ID) == "" {
			return modelRefreshCacheEntry{}, false
		}
		model := saved.ModelInfo
		model.CatalogName = saved.CatalogName
		model.NativeCapabilities = saved.NativeCapabilities
		model.MaxContextLength = saved.MaxContextLength
		model.SupportConfigurationUpdate = saved.SupportConfigurationUpdate
		model.ExplicitThinking = saved.ExplicitThinking
		model.ExplicitInputModalities = saved.ExplicitInputModalities
		model.IsCompat = saved.IsCompat
		model.UserDefined = saved.UserDefined
		entry.models = append(entry.models, model)
	}
	return entry, true
}

func saveAntigravityCatalogEntry(cfg *config.Config, auth *coreauth.Auth, entry modelRefreshCacheEntry) error {
	path, scope := antigravityCatalogSnapshotTarget(cfg, auth, entry.identity)
	if path == "" {
		return nil
	}
	snapshot := antigravityCatalogSnapshot{
		GrantScope: scope, ClientVersion: entry.identity.catalogVersion, ObservedAt: entry.observedAt,
		Models: make([]antigravityCatalogModel, 0, len(entry.models)),
	}
	for _, model := range entry.models {
		snapshot.Models = append(
			snapshot.Models, antigravityCatalogModel{
				ModelInfo: model, CatalogName: model.CatalogName, NativeCapabilities: model.NativeCapabilities,
				MaxContextLength: model.MaxContextLength, SupportConfigurationUpdate: model.SupportConfigurationUpdate,
				ExplicitThinking: model.ExplicitThinking, ExplicitInputModalities: model.ExplicitInputModalities,
				IsCompat: model.IsCompat, UserDefined: model.UserDefined,
			},
		)
	}
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return err
	}
	if len(raw) > antigravityCatalogMaxBytes {
		return fmt.Errorf("the Antigravity catalog snapshot exceeds %d bytes", antigravityCatalogMaxBytes)
	}
	return internalauth.WriteTokenFileAtomic(path, raw)
}
