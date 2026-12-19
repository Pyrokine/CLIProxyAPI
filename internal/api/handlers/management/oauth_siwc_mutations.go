package management

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	authfile "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/codex"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	sdkAuth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func readSIWCBindTarget(authDir string, target *coreauth.Auth) (
	dir, path string,
	raw []byte,
	metadata map[string]any,
	err error,
) {
	dir, err = util.ResolveAuthDir(authDir)
	if err != nil {
		return
	}
	path = strings.TrimSpace(target.Attributes[coreauth.AttributePath])
	if !filepath.IsAbs(path) || !strings.EqualFold(filepath.Ext(path), ".json") {
		err = errors.New("the Codex OAuth target needs an existing credential file")
		return
	}
	rel, errRel := filepath.Rel(dir, path)
	if errRel != nil || !filepath.IsLocal(rel) {
		err = errors.New("the Codex OAuth target is not in the credential directory")
		return
	}
	canonical, errCanonical := filepath.EvalSymlinks(path)
	if errCanonical != nil || !authFilePathsEqual(path, canonical) {
		err = errors.New("the Codex OAuth target contains a redirected path")
		return
	}
	path = canonical
	root, err := os.OpenRoot(dir)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	info, err := root.Lstat(rel)
	if err != nil {
		return dir, path, nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return dir, path, nil, nil, errors.New("the Codex OAuth target is not a regular file")
	}
	file, err := root.Open(rel)
	if err != nil {
		return dir, path, nil, nil, err
	}
	defer func() { _ = file.Close() }()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(opened, info) {
		return dir, path, nil, nil, errors.New("the Codex OAuth target changed during read")
	}
	const maxCredentialBytes = 2 << 20
	raw, err = io.ReadAll(io.LimitReader(file, maxCredentialBytes+1))
	if err != nil || len(raw) > maxCredentialBytes {
		return dir, path, nil, nil, errors.New("the Codex OAuth target could not be read")
	}
	metadata, err = coreauth.DecodeCredentialMetadata(raw)
	if err != nil || !strings.EqualFold(stringValue(metadata, "type"), "codex") || stringValue(
		metadata, "access_token",
	) == "" ||
		stringValue(metadata, "access_token") != stringValue(target.Metadata, "access_token") ||
		stringValue(metadata, "id_token") != stringValue(target.Metadata, "id_token") {
		return dir, path, nil, nil, errors.New("the Codex OAuth target changed or is invalid")
	}
	if enabled, ok := sdkAuth.ParseCredentialBool(metadata["disabled"]); ok && enabled {
		return dir, path, nil, nil, errors.New("the Codex OAuth target is disabled")
	}
	return dir, path, raw, metadata, nil
}

var errSIWCPreferenceUnavailable = errors.New("ChatGPT authorization cannot be changed for this credential")

func canEnableSIWC(metadata map[string]any, clientID string, now time.Time) bool {
	grant := codex.SIWCFromMetadata(metadata)
	return grant.ClientID == clientID && grant.Usable(now) &&
		codex.ValidateSIWCAccount(stringValue(metadata, "id_token"), grant) == nil
}

func (h *Handler) persistSIWCPreference(
	ctx context.Context,
	target *coreauth.Auth,
	revision string,
	enabled bool,
) (*coreauth.Auth, error) {
	cfg := h.configSnapshot()
	if !h.siwcConfigured(cfg) || !strings.EqualFold(target.Provider, "codex") || !siwcBindEligible(target) {
		return nil, errSIWCPreferenceUnavailable
	}
	if revision != authAttribute(target, coreauth.PersistedSHA256Attribute) {
		return nil, coreauth.ErrAuthGenerationConflict
	}
	dir, path, _, _, err := readSIWCBindTarget(cfg.AuthDir, target)
	if err != nil {
		return nil, coreauth.ErrAuthGenerationConflict
	}
	ctx = coreauth.WithExpectedAuthGeneration(ctx, target.Generation)
	return h.authManager.MutatePersistentAuth(
		ctx, target.ID, func(mutationCtx context.Context) (*coreauth.Auth, error) {
			_, unlock, err := authfile.LockTokenFileMutation(mutationCtx, path)
			if err != nil {
				return nil, err
			}
			defer unlock()
			currentConfig := h.configSnapshot()
			if !h.siwcConfigured(currentConfig) || currentConfig.AuthDir != cfg.AuthDir ||
				currentConfig.CodexSIWCClientID != cfg.CodexSIWCClientID {
				return nil, coreauth.ErrAuthGenerationConflict
			}
			_, currentPath, data, disk, err := readSIWCBindTarget(dir, target)
			if err != nil || !authFilePathsEqual(currentPath, path) {
				return nil, coreauth.ErrAuthGenerationConflict
			}
			digest, err := coreauth.DigestPersistedJSON(data)
			if err != nil || hex.EncodeToString(digest[:]) != revision {
				return nil, coreauth.ErrAuthGenerationConflict
			}
			if enabled && !canEnableSIWC(disk, cfg.CodexSIWCClientID, time.Now()) {
				return nil, errSIWCPreferenceUnavailable
			}
			target.Metadata["use_siwc"] = enabled
			raw, err := json.Marshal(target.Metadata)
			if err != nil {
				return nil, err
			}
			if err = applyPersistedAuthDigest(target, raw); err != nil {
				return nil, err
			}
			if err = mutationCtx.Err(); err != nil {
				return nil, err
			}
			if err = authfile.WriteTokenFileAtomic(path, raw); err != nil {
				return nil, err
			}
			RecordMutationEffect(mutationCtx, "credential.persisted", "credential")
			return target, nil
		},
	)
}

func (f *siwcBindFlow) save(ctx context.Context, grant codex.SIWCTokenData) error {
	cfg := f.owner.configSnapshot()
	if !f.owner.siwcConfigured(cfg) || cfg.CodexSIWCClientID != f.clientID || f.owner.authManager != f.manager ||
		!grant.Usable(time.Now()) {
		return errors.New("SIWC binding is no longer authorized")
	}
	dir, err := util.ResolveAuthDir(cfg.AuthDir)
	if err != nil || !authFilePathsEqual(dir, f.authDir) {
		return errors.New("SIWC credential directory changed")
	}
	ctx = coreauth.WithExpectedAuthGeneration(ctx, f.auth.Generation)
	updated, err := f.manager.MutatePersistentAuth(
		ctx, f.auth.ID, func(mutationCtx context.Context) (*coreauth.Auth, error) {
			_, unlock, err := authfile.LockTokenFileMutation(mutationCtx, f.path)
			if err != nil {
				return nil, err
			}
			defer unlock()
			_, currentPath, data, disk, err := readSIWCBindTarget(f.authDir, f.auth)
			if err != nil || !authFilePathsEqual(currentPath, f.path) || sha256.Sum256(data) != f.digest {
				return nil, errors.New("SIWC credential changed while authorization was pending")
			}
			if err = codex.ValidateSIWCAccount(stringValue(disk, "id_token"), grant); err != nil {
				return nil, err
			}
			disk["use_siwc"] = true
			disk["siwc"] = grant.Metadata()
			raw, err := json.Marshal(disk)
			if err != nil {
				return nil, err
			}
			next := f.auth.Clone()
			next.Metadata = disk
			next.UpdatedAt = time.Now()
			if err = applyPersistedAuthDigest(next, raw); err != nil {
				return nil, err
			}
			if err = mutationCtx.Err(); err != nil {
				return nil, err
			}
			if err = authfile.WriteTokenFileAtomic(f.path, raw); err != nil {
				return nil, err
			}
			RecordMutationEffect(mutationCtx, "credential.persisted", "credential")
			return next, nil
		},
	)
	if err == nil && updated == nil {
		return errors.New("SIWC credential is no longer managed")
	}
	return err
}
