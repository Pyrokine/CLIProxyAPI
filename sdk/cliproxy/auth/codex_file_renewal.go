package auth

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	authfile "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
)

type codexFileRenewalStore interface {
	Store
	ValidateCodexFileRenewalPath(string) error
	PrepareCodexFileRenewal([]byte, *Auth, *Auth) ([]byte, *Auth, error)
}

type codexFileRenewal struct {
	store  codexFileRenewalStore
	before *Auth
}

type codexFileCommit struct {
	store               codexFileRenewalStore
	before, after       PersistedVersion
	oldBytes, nextBytes []byte
}

func (m *Manager) prepareCodexFileCommit(renewal *codexFileRenewal, path string, updated *Auth) (
	*codexFileCommit,
	*Auth,
	error,
) {
	if !m.isCodexFileRenewalStore(renewal.store) {
		return nil, nil, fmt.Errorf("credential store changed during renewal: %w", ErrAuthGenerationConflict)
	}
	if err := renewal.store.ValidateCodexFileRenewalPath(path); err != nil {
		return nil, nil, err
	}
	raw, err := authfile.ReadTokenFile(path)
	if err != nil {
		return nil, nil, err
	}
	payload, next, err := renewal.store.PrepareCodexFileRenewal(raw, renewal.before, updated)
	if err != nil {
		return nil, nil, err
	}
	beforeDigest, err := DigestPersistedJSON(raw)
	if err != nil {
		return nil, nil, err
	}
	nextDigest, err := DigestPersistedJSON(payload)
	if err != nil {
		return nil, nil, err
	}
	return &codexFileCommit{
		store: renewal.store, oldBytes: raw, nextBytes: payload,
		before: PersistedVersion{Path: path, SHA256: beforeDigest},
		after:  PersistedVersion{Path: path, SHA256: nextDigest},
	}, next, nil
}

func (m *Manager) retryCodexFileCommit(ctx context.Context, id string, commit *codexFileCommit) error {
	if !m.isCodexFileRenewalStore(commit.store) {
		return errRefreshPersistedVersionChanged
	}
	path := commit.before.Path
	_, unlock, err := authfile.LockTokenFileMutation(ctx, path)
	if err != nil {
		return err
	}
	defer unlock()
	if err = commit.store.ValidateCodexFileRenewalPath(path); err != nil {
		return errors.Join(errRefreshPersistedVersionChanged, err)
	}
	raw, err := authfile.ReadTokenFile(path)
	if err != nil {
		return errors.Join(errRefreshPersistedVersionChanged, err)
	}
	digest, err := DigestPersistedJSON(raw)
	if err != nil || digest != commit.before.SHA256 && digest != commit.after.SHA256 {
		return errors.Join(errRefreshPersistedVersionChanged, err)
	}
	return m.writeCodexFileCommit(ctx, id, commit.after, commit.nextBytes, digest == commit.after.SHA256)
}

func (m *Manager) isCodexFileRenewalStore(store codexFileRenewalStore) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return !m.HomeEnabled() && reflect.TypeOf(store).Comparable() && m.store == store
}

// The caller holds both the persistence and file locks through publication or rollback.
func (m *Manager) writeCodexFileCommit(
	ctx context.Context,
	id string,
	version PersistedVersion,
	raw []byte,
	unchanged bool,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	var err error
	if unchanged {
		err = authfile.SecureTokenFile(version.Path)
	} else {
		err = authfile.WriteTokenFileAtomic(version.Path, raw)
	}
	if err == nil {
		m.persistedAuthVersions.Store(id, version)
	}
	return err
}
