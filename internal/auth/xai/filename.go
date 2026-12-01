package xai

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	internalauth "github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

// CredentialFileName keys known accounts by subject, independent of the email returned on a login.
func CredentialFileName(subject string) string {
	if subject = strings.TrimSpace(subject); subject != "" {
		return fmt.Sprintf("xai-sub-%x.json", sha256.Sum256([]byte(subject)))
	}
	return "xai-unidentified-" + strings.ToLower(rand.Text()) + ".json"
}

// CreateLoginRecord builds the same credential for the SDK and management login flows.
func (a *Auth) CreateLoginRecord(bundle *AuthBundle) (*coreauth.Auth, error) {
	storage := a.createTokenStorage(bundle)
	if storage == nil || !storage.deviceExchange || strings.TrimSpace(storage.AccessToken) == "" {
		return nil, errors.New("xAI device exchange returned no usable credential")
	}
	// This ID token comes from the HTTPS device exchange, not the browser request or credential upload.
	storage.Email, storage.Subject = parseJWTIdentity(storage.IDToken)
	name := CredentialFileName(storage.Subject)
	label := storage.Email
	if label == "" {
		label = "xAI"
	}
	metadata := map[string]any{
		"type": "xai", "auth_kind": "oauth", "access_token": storage.AccessToken,
		"refresh_token": storage.RefreshToken, "id_token": storage.IDToken, "token_type": storage.TokenType,
		"expires_in": storage.ExpiresIn, "expired": storage.Expire, "last_refresh": storage.LastRefresh,
		"base_url": storage.BaseURL, "token_endpoint": storage.TokenEndpoint,
	}
	if storage.Email != "" {
		metadata["email"] = storage.Email
	}
	if storage.Subject != "" {
		metadata["sub"] = storage.Subject
	}
	return &coreauth.Auth{
		ID: name, FileName: name, Provider: "xai", Label: label, Storage: storage, Metadata: metadata,
		Attributes: map[string]string{"auth_kind": "oauth", "base_url": storage.BaseURL},
	}, nil
}

// LoginSubject distinguishes an authenticated device result from arbitrary credential metadata.
func LoginSubject(record *coreauth.Auth) (string, bool) {
	if record == nil {
		return "", false
	}
	storage, ok := record.Storage.(*TokenStorage)
	if !ok || storage == nil || !storage.deviceExchange || record.Provider != "xai" ||
		record.Metadata["type"] != "xai" || record.Metadata["auth_kind"] != "oauth" ||
		record.Metadata["id_token"] != storage.IDToken || metadataString(record.Metadata, "sub") != storage.Subject {
		return "", false
	}
	_, subject := parseJWTIdentity(storage.IDToken)
	return subject, subject == storage.Subject
}

// StoredSubject returns the recorded OAuth owner only when the stored identity fields agree.
func StoredSubject(metadata map[string]any) string {
	if !strings.EqualFold(metadataString(metadata, "type"), "xai") ||
		(&coreauth.Auth{Metadata: metadata}).AuthKind() != coreauth.AuthKindOAuth {
		return ""
	}
	subject := metadataString(metadata, "sub")
	_, tokenSubject := parseJWTIdentity(metadataString(metadata, "id_token"))
	if tokenSubject != "" && tokenSubject != subject {
		return ""
	}
	return subject
}

// ResolveLocalLoginName keeps a proven predecessor at its original path.
func ResolveLocalLoginName(ctx context.Context, dir string, record *coreauth.Auth) (string, error) {
	subject, trusted := LoginSubject(record)
	if !trusted {
		return "", coreauth.ErrAuthGenerationConflict
	}
	if subject == "" {
		return record.FileName, nil
	}
	name := CredentialFileName(subject)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return name, nil
	}
	if err != nil {
		return "", fmt.Errorf("list xAI credential directory: %w", err)
	}
	legacyEmail := "xai-" + sanitizeFileSegment(metadataString(record.Metadata, "email")) + ".json"
	legacySubject := "xai-" + sanitizeFileSegment(subject) + ".json"
	var match string
	canonicalPresent := false
	for _, entry := range entries {
		if err = ctx.Err(); err != nil {
			return "", err
		}
		candidate := entry.Name()
		if strings.EqualFold(candidate, name) {
			canonicalPresent = true
			continue
		}
		if !strings.HasPrefix(candidate, "xai-") || !strings.HasSuffix(candidate, ".json") ||
			strings.HasPrefix(candidate, "xai-unidentified-") ||
			strings.HasPrefix(candidate, "xai-sub-") && len(candidate) == len(name) {
			continue
		}
		metadata, errRead := ReadCredentialMetadata(filepath.Join(dir, candidate))
		if errRead != nil {
			if strings.EqualFold(candidate, legacyEmail) || strings.EqualFold(candidate, legacySubject) {
				return "", fmt.Errorf("read xAI predecessor %s: %w", candidate, errRead)
			}
			continue
		}
		if StoredSubject(metadata) == subject {
			if match != "" {
				return "", fmt.Errorf(
					"multiple xAI credentials match the authorized subject: %w", coreauth.ErrAuthGenerationConflict,
				)
			}
			match = candidate
		}
	}
	if match == "" {
		return name, nil
	}
	if canonicalPresent {
		return "", fmt.Errorf(
			"both current and predecessor xAI credentials exist: %w", coreauth.ErrAuthGenerationConflict,
		)
	}
	return match, nil
}

// ReadCredentialMetadata reads a credential without following a redirected path.
func ReadCredentialMetadata(path string) (map[string]any, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("xAI credential is not a regular file")
	}
	raw, err := internalauth.ReadTokenFile(path)
	if err != nil {
		return nil, err
	}
	return coreauth.DecodeCredentialMetadata(raw)
}

// MergeLoginCredential preserves only settings belonging to the authenticated xAI owner.
func MergeLoginCredential(record *coreauth.Auth, existing map[string]any) error {
	subject, trusted := LoginSubject(record)
	if !trusted || subject == "" || StoredSubject(existing) != subject {
		return coreauth.ErrAuthGenerationConflict
	}
	return coreauth.MergeExistingAuthMetadata(record, existing)
}

func metadataString(metadata map[string]any, key string) string {
	value, _ := metadata[key].(string)
	return strings.TrimSpace(value)
}
