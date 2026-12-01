package store

import (
	"encoding/json"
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

func readStoredAuthMetadata(path string) ([]byte, map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, fmt.Errorf("read file: %w", err)
	}
	if len(data) == 0 {
		return nil, nil, nil
	}
	metadata := make(map[string]any)
	if err := json.Unmarshal(data, &metadata); err != nil {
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
