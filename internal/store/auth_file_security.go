package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	internalauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	cliproxyauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func secureAuthDirectory(path string) error {
	root, err := util.OpenOrCreateDirectoryRoot(path, 0o700)
	if err != nil {
		return err
	}
	if err = root.Close(); err != nil {
		return fmt.Errorf("close auth directory root: %w", err)
	}
	return nil
}

func secureAuthFilePath(path string) error {
	if err := secureAuthDirectory(filepath.Dir(path)); err != nil {
		return err
	}
	return internalauth.SecureTokenFile(path)
}

func writeAuthFile(path string, data []byte) error {
	return internalauth.WriteTokenFileAtomic(path, data)
}

func readAuthSavePayload(path string) ([]byte, error) {
	data, err := internalauth.ReadTokenFile(path)
	if err != nil {
		return nil, fmt.Errorf("read credential for save: %w", err)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("read credential for save: empty file")
	}
	return data, nil
}

func saveMirroredAuth(
	ctx context.Context, auth *cliproxyauth.Auth, path, authDir, store string, migrating bool,
	resolveID func(string) (string, error), persist func(context.Context, string, []byte) error,
) (savedPath string, err error) {
	if auth.Disabled && !cliproxyauth.HasAuthCreationIntent(ctx) && !migrating {
		if _, errStat := os.Stat(path); errors.Is(errStat, fs.ErrNotExist) {
			return "", nil
		} else if errStat != nil {
			return "", fmt.Errorf("%s: stat disabled credential: %w", store, errStat)
		}
	}
	if err = secureAuthDirectory(filepath.Dir(path)); err != nil {
		return "", fmt.Errorf("%s: secure auth directory: %w", store, err)
	}
	fileSnapshot, errSnapshot := captureFileMutationSnapshot(path)
	if errSnapshot != nil {
		return "", errSnapshot
	}
	fileMutated := false
	remoteAttempted := false
	mutationComplete := false
	defer func() {
		if mutationComplete {
			return
		}
		if fileMutated {
			err = errors.Join(err, restoreFileMutationSnapshot(path, fileSnapshot))
		}
		if remoteAttempted || err != nil && fileMutated {
			err = errors.Join(cliproxyauth.ErrAuthDurableStateUncertain, err)
		}
		if err != nil {
			savedPath = ""
		}
	}()

	if errPrepare := cliproxyauth.PrepareAuthForPersistence(auth); errPrepare != nil {
		return "", errPrepare
	}
	switch {
	case auth.Storage != nil:
		fileMutated = true
		if err = auth.Storage.SaveTokenToFile(path); err != nil {
			return "", err
		}
		if err = secureAuthFilePath(path); err != nil {
			return "", fmt.Errorf("%s: secure stored token: %w", store, err)
		}
	case auth.Metadata != nil:
		raw, errMarshal := json.Marshal(auth.Metadata)
		if errMarshal != nil {
			return "", fmt.Errorf("%s: marshal metadata: %w", store, errMarshal)
		}
		existing, errRead := os.ReadFile(path)
		if err = ctx.Err(); err != nil {
			return "", err
		}
		if errRead == nil && util.JSONEqual(existing, raw) {
			if err = secureAuthFilePath(path); err != nil {
				return "", fmt.Errorf("%s: secure existing metadata: %w", store, err)
			}
			break
		}
		if errRead != nil && !errors.Is(errRead, fs.ErrNotExist) {
			return "", fmt.Errorf("%s: read existing metadata: %w", store, errRead)
		}
		fileMutated = true
		if errWrite := writeAuthFile(path, raw); errWrite != nil {
			return "", fmt.Errorf("%s: write auth file: %w", store, errWrite)
		}
	default:
		return "", fmt.Errorf("%s: nothing to persist for %s", store, auth.ID)
	}

	remoteID := path
	if resolveID != nil {
		remoteID, err = resolveID(path)
		if err != nil {
			return "", err
		}
	}
	data, err := readAuthSavePayload(path)
	if err != nil {
		return "", err
	}
	if err = ctx.Err(); err != nil {
		return "", err
	}

	remoteAttempted = true
	if err = persist(ctx, remoteID, data); err != nil {
		return "", err
	}
	mutationComplete = true
	if auth.Attributes == nil {
		auth.Attributes = make(map[string]string)
	}
	auth.Attributes["path"] = path
	auth.FileName = cliproxyauth.ResolvePersistedAuthFileName(path, authDir)
	cliproxyauth.RecordPersistedAuthVersion(ctx, path)
	return path, nil
}

func deleteMirroredAuthIfVersion(
	ctx context.Context, path string, version cliproxyauth.PersistedVersion,
	deleteRemote func(context.Context, string, cliproxyauth.PersistedVersion) (bool, error),
) (bool, error) {
	deletion, matched, errPrepare := cliproxyauth.PrepareDurablePersistedFileDeletion(path, version)
	if errPrepare != nil || !matched {
		return false, errPrepare
	}
	deleted, errDelete := deleteRemote(ctx, path, version)
	if errDelete != nil {
		return false, errors.Join(errDelete, deletion.Rollback())
	}
	if !deleted {
		return false, deletion.Rollback()
	}
	if errCommit := deletion.Commit(); errCommit != nil {
		return false, errors.Join(cliproxyauth.ErrAuthDurableStateUncertain, errCommit)
	}
	return true, nil
}

func readStoredAuthMetadata(path string) ([]byte, map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("read file: %w", err)
	}
	if len(data) == 0 {
		return nil, nil, nil
	}
	metadata, err := cliproxyauth.DecodeCredentialMetadata(data)
	if err != nil {
		return nil, nil, fmt.Errorf("unmarshal auth json: %w", err)
	}
	cliproxyauth.NormalizeCredentialMetadata(metadata)
	if err := cliproxyauth.ValidateAuthWeight(&cliproxyauth.Auth{Metadata: metadata}); err != nil {
		return nil, nil, err
	}
	return data, metadata, nil
}

func secureAuthTree(root string) error {
	root = strings.TrimSpace(root)
	if root == "" {
		return fmt.Errorf("auth directory is empty")
	}
	if err := secureAuthDirectory(root); err != nil {
		return err
	}
	return filepath.WalkDir(
		root,
		func(path string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if entry.IsDir() || !strings.EqualFold(filepath.Ext(entry.Name()), ".json") {
				return nil
			}
			return secureAuthFilePath(path)
		},
	)
}
