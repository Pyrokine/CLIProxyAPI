// Package claude provides authentication and token management functionality
// for Anthropic's Claude AI services. It handles OAuth2 token storage, serialization,
// and retrieval for maintaining authenticated sessions with the Claude API.
package claude

import (
	"maps"
	"strings"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

// TokenStorage stores OAuth2 token information for Anthropic Claude API authentication.
// It maintains compatibility with the existing auth system while adding Claude-specific fields
// for managing access tokens, refresh tokens, and user account information.
type TokenStorage struct {
	// IDToken is the JWT ID token containing user claims and identity information.
	IDToken string `json:"id_token"`

	// AccessToken is the OAuth2 access token used for authenticating API requests.
	AccessToken string `json:"access_token"`

	// RefreshToken is used to obtain new access tokens when the current one expires.
	RefreshToken string `json:"refresh_token"`

	// LastRefresh is the timestamp of the last token refresh operation.
	LastRefresh string `json:"last_refresh"`

	// Email is the Anthropic account email address associated with this token.
	Email string `json:"email"`

	// AccountUUID identifies the Anthropic account returned by OAuth.
	AccountUUID string `json:"account_uuid,omitempty"`

	// OrganizationUUID identifies the Anthropic organization returned by OAuth.
	OrganizationUUID string `json:"organization_uuid,omitempty"`

	// OrganizationName is the display name returned by OAuth.
	OrganizationName string `json:"organization_name,omitempty"`

	OrganizationType string `json:"organization_type,omitempty"`
	RateLimitTier    string `json:"rate_limit_tier,omitempty"`
	ProfileResolved  bool   `json:"-"`

	// DeviceIDs contains the device identity assigned to this credential.
	DeviceIDs []string `json:"claude_device_ids,omitempty"`

	// Type indicates the authentication provider type, always "claude" for this storage.
	Type string `json:"type"`

	// Expire is the timestamp when the current access token expires.
	Expire string `json:"expired"`

	// Metadata holds arbitrary key-value pairs injected via hooks.
	// It is not exported to JSON directly to allow flattening during serialization.
	Metadata map[string]any `json:"-"`
}

// ClaudeProfileResolved carries the current OAuth result across the immediate login merge.
func (ts *TokenStorage) ClaudeProfileResolved() bool {
	return ts != nil && ts.ProfileResolved
}

func (ts *TokenStorage) CloneForPersistence() coreauth.TokenStorage {
	if ts == nil {
		return nil
	}
	copyStorage := *ts
	copyStorage.DeviceIDs = append([]string(nil), ts.DeviceIDs...)
	copyStorage.Metadata = maps.Clone(ts.Metadata)
	return &copyStorage
}

// SetMetadata injects metadata before the token is persisted.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
func (ts *TokenStorage) SetMetadata(meta map[string]any) {
	ts.Metadata = meta
}

// SaveTokenToFile serializes the Claude token storage to a JSON file.
// This method creates the necessary directory structure and writes the token
// data in JSON format to the specified file path for persistent storage.
// It merges any injected metadata into the top-level JSON object.
//
// Parameters:
//   - authFilePath: The full path where the token file should be saved
//
// Returns:
//   - error: An error if the operation fails, nil otherwise
func (ts *TokenStorage) SaveTokenToFile(authFilePath string) error {
	ts.Type = "claude"
	if ts.Metadata != nil {
		ts.OrganizationType, _ = ts.Metadata["organization_type"].(string)
		ts.RateLimitTier, _ = ts.Metadata["rate_limit_tier"].(string)
	}
	return auth.SaveTokenJSON(authFilePath, ts, ts.Metadata)
}

// ApplyTokenData updates token and profile fields together under the credential metadata lock.
func ApplyTokenData(credential *coreauth.Auth, data *TokenData) {
	if credential == nil || data == nil {
		return
	}
	claudeDevicePoolMu.Lock()
	defer claudeDevicePoolMu.Unlock()
	if credential.Metadata == nil {
		credential.Metadata = make(map[string]any)
	}
	metadata := credential.Metadata
	previousOrganization, _ := metadata["organization_type"].(string)
	for key, value := range map[string]string{
		"access_token": data.AccessToken, "refresh_token": data.RefreshToken,
		"email": data.Email, "account_uuid": data.AccountUUID,
		"organization_uuid": data.OrganizationUUID, "organization_name": data.OrganizationName,
		"expired": data.Expire,
	} {
		if value = strings.TrimSpace(value); value != "" {
			metadata[key] = value
		}
	}
	organizationType := strings.TrimSpace(data.OrganizationType)
	rateLimitTier := strings.TrimSpace(data.RateLimitTier)
	if data.ProfileResolved || organizationType != "" {
		metadata["organization_type"] = organizationType
	}
	if data.ProfileResolved || rateLimitTier != "" ||
		(organizationType != "" && organizationType != strings.TrimSpace(previousOrganization)) {
		metadata["rate_limit_tier"] = rateLimitTier
	}
	for _, key := range []string{"organization_type", "rate_limit_tier"} {
		value, _ := metadata[key].(string)
		if value = strings.TrimSpace(value); value == "" {
			delete(metadata, key)
		} else {
			metadata[key] = value
		}
		if _, exists := credential.Attributes[key]; exists {
			if value == "" {
				delete(credential.Attributes, key)
			} else {
				credential.Attributes[key] = value
			}
		}
	}
	if data.AccessToken != "" {
		metadata["type"] = "claude"
		metadata["last_refresh"] = time.Now().Format(time.RFC3339)
	}
	if stored, ok := credential.Storage.(*TokenStorage); ok && stored != nil {
		storage := stored.CloneForPersistence().(*TokenStorage)
		for key, target := range map[string]*string{
			"access_token": &storage.AccessToken, "refresh_token": &storage.RefreshToken,
			"email": &storage.Email, "account_uuid": &storage.AccountUUID,
			"organization_uuid": &storage.OrganizationUUID, "organization_name": &storage.OrganizationName,
			"expired": &storage.Expire, "last_refresh": &storage.LastRefresh,
		} {
			if value, ok := metadata[key].(string); ok && value != "" {
				*target = value
			}
		}
		storage.ProfileResolved = data.ProfileResolved
		storage.OrganizationType, _ = metadata["organization_type"].(string)
		storage.RateLimitTier, _ = metadata["rate_limit_tier"].(string)
		storage.Metadata = maps.Clone(metadata)
		credential.Storage = storage
	}
}
