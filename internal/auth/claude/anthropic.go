package claude

// TokenData holds OAuth token information from Anthropic.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
type TokenData struct {
	// AccessToken is the OAuth2 access token for API access
	AccessToken string `json:"access_token"`
	// RefreshToken is used to obtain new access tokens
	RefreshToken string `json:"refresh_token"`
	// Email is the Anthropic account email
	Email string `json:"email"`
	// AccountUUID identifies the Anthropic account returned by OAuth.
	AccountUUID string `json:"account_uuid"`
	// OrganizationUUID identifies the Anthropic organization returned by OAuth.
	OrganizationUUID string `json:"organization_uuid"`
	// OrganizationName is the display name returned by OAuth.
	OrganizationName string `json:"organization_name"`
	OrganizationType string `json:"organization_type,omitempty"`
	RateLimitTier    string `json:"rate_limit_tier,omitempty"`
	// ProfileResolved makes a successful profile authoritative even when it omits plan fields.
	ProfileResolved bool `json:"-"`
	// Expire is the timestamp of the token expire
	Expire string `json:"expired"`
}

// AuthBundle aggregates authentication data after OAuth flow completion.
//
//goland:noinspection GoUnnecessarilyExportedIdentifiers
type AuthBundle struct {
	// APIKey is the Anthropic API key obtained from token exchange
	APIKey string `json:"api_key"`
	// TokenData contains the OAuth tokens from the authentication flow
	TokenData TokenData `json:"token_data"`
	// DeviceIDs contains the device identity persisted with this credential.
	DeviceIDs []string `json:"claude_device_ids"`
	// LastRefresh is the timestamp of the last token refresh
	LastRefresh string `json:"last_refresh"`
}
