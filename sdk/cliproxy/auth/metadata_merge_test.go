package auth

import (
	"context"
	"maps"
	"testing"
)

type metadataSetterStorage struct {
	Cookie   string `json:"cookie"`
	Portal   string `json:"portal,omitempty"`
	metadata map[string]any
}

func (*metadataSetterStorage) SaveTokenToFile(string) error { return nil }

func (s *metadataSetterStorage) SetMetadata(metadata map[string]any) {
	s.metadata = metadata
}

func TestMergeExistingAuthMetadataPreservesCredentialSettings(t *testing.T) {
	storage := &metadataSetterStorage{Cookie: "new-cookie"}
	target := &Auth{
		Provider: "claude",
		Storage:  storage,
		Metadata: map[string]any{
			"type":         "claude",
			"access_token": "new-token",
		},
	}
	existing := map[string]any{
		"type":                "claude",
		"access_token":        "old-token",
		"refresh_token":       "old-refresh",
		"cookie":              "old-cookie",
		"disabled":            true,
		"weight":              float64(7),
		"proxy-url":           "http://proxy.example",
		"prefix":              "team",
		"headers":             map[string]any{"X-Team": "blue"},
		"disable-cooling":     false,
		"request-retry":       float64(0),
		"fingerprint-profile": "claude-code-cli",
		"note":                "keep me",
	}

	if errMerge := MergeExistingAuthMetadata(target, existing); errMerge != nil {
		t.Fatalf("MergeExistingAuthMetadata() error = %v", errMerge)
	}
	if target.Metadata["access_token"] != "new-token" {
		t.Fatalf("access_token = %#v, want newly acquired token", target.Metadata["access_token"])
	}
	if _, exists := target.Metadata["refresh_token"]; exists {
		t.Fatalf("old refresh token was merged: %#v", target.Metadata["refresh_token"])
	}
	if _, exists := target.Metadata["cookie"]; exists || storage.Cookie != "new-cookie" {
		t.Fatalf("new storage credential was replaced: metadata=%#v cookie=%q", target.Metadata, storage.Cookie)
	}
	if !target.Disabled || target.Status != StatusDisabled {
		t.Fatalf("disabled/status = %t/%s", target.Disabled, target.Status)
	}
	if target.ProxyURL != "http://proxy.example" || target.Prefix != "team" {
		t.Fatalf("proxy/prefix = %q/%q", target.ProxyURL, target.Prefix)
	}
	if target.Attributes[AttributeWeight] != "7" || target.Attributes["header:X-Team"] != "blue" {
		t.Fatalf("projected attributes = %#v", target.Attributes)
	}
	if target.Metadata["disable_cooling"] != false || target.Metadata["request_retry"] != float64(0) {
		t.Fatalf("cooling/retry metadata = %#v", target.Metadata)
	}
	if target.Metadata[AttributeClaudeFingerprintProfile] != "claude-code-cli" || target.Metadata["note"] != "keep me" {
		t.Fatalf("profile/custom metadata = %#v", target.Metadata)
	}
	for _, legacyKey := range []string{"proxy-url", "disable-cooling", "request-retry", "fingerprint-profile"} {
		if _, exists := target.Metadata[legacyKey]; exists {
			t.Fatalf("legacy key %q was retained: %#v", legacyKey, target.Metadata)
		}
	}
	if storage.metadata["note"] != "keep me" {
		t.Fatalf("storage metadata = %#v", storage.metadata)
	}
}

type metadataRawStorage struct {
	metadataSetterStorage
	raw []byte
}

func (s *metadataRawStorage) RawJSON() []byte { return s.raw }

func TestMergeExistingAuthMetadataPreservesRawStorageAuthority(t *testing.T) {
	for _, raw := range []string{
		`{"type":"custom-sso","value":"new","portal":"new-portal","account_id":9007199254740993}`,
		``, `{`, `[]`,
	} {
		t.Run(
			raw, func(t *testing.T) {
				storage := &metadataRawStorage{raw: []byte(raw)}
				target := &Auth{Provider: "custom-sso", Storage: storage}
				err := MergeExistingAuthMetadata(
					target, map[string]any{
						"value": "old", "portal": "old-portal", "account_id": "old-account", "note": "keep",
					},
				)
				if raw == "" || raw == "{" || raw == "[]" {
					if err == nil || storage.metadata != nil {
						t.Fatalf("invalid raw storage accepted: err=%v metadata=%v", err, storage.metadata)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				for _, key := range []string{"value", "portal", "account_id"} {
					if _, exists := target.Metadata[key]; exists {
						t.Fatalf("previous storage field %s was restored: %v", key, target.Metadata[key])
					}
				}
				if target.Metadata["note"] != "keep" || storage.metadata["note"] != "keep" ||
					string(storage.raw) != raw {
					t.Fatal("user settings or newly authenticated storage changed")
				}
			},
		)
	}
}

func TestMergeExistingAuthMetadataDoesNotRestoreMetaDCA(t *testing.T) {
	for _, tc := range []struct {
		metadata map[string]any
		wantDCA  any
	}{
		{metadata: map[string]any{"access_token": "dca:new"}},
		{metadata: map[string]any{"access_token": "dca:new", "dca_token": "dca:new"}, wantDCA: "dca:new"},
	} {
		auth := &Auth{Provider: "meta", Metadata: tc.metadata}
		err := MergeExistingAuthMetadata(
			auth, map[string]any{
				"dca_token": "dca:old", "dca_expired": "old expiry",
				"dca_expires_at": int64(42), "api_key": "old-key", "priority": 3,
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		for _, field := range []string{"dca_expired", "dca_expires_at", "api_key"} {
			if _, exists := auth.Metadata[field]; exists {
				t.Fatalf("restored old Meta field %s: %#v", field, auth.Metadata)
			}
		}
		if auth.Metadata["dca_token"] != tc.wantDCA || auth.Metadata["priority"] != 3 {
			t.Fatalf("Meta DCA or priority changed: %#v", auth.Metadata)
		}
	}
}

func TestMergeExistingAuthMetadataKeepsExplicitDisabledState(t *testing.T) {
	target := &Auth{Disabled: true, Status: StatusDisabled, Metadata: map[string]any{"disabled": false}}
	if errMerge := MergeExistingAuthMetadata(target, map[string]any{"disabled": true}); errMerge != nil {
		t.Fatal(errMerge)
	}
	if target.Disabled || target.Status != StatusActive || target.Metadata["disabled"] != false {
		t.Fatalf(
			"explicit disabled state changed: disabled=%t status=%s metadata=%#v",
			target.Disabled,
			target.Status,
			target.Metadata,
		)
	}
}

func TestMergeExistingAuthMetadataKeepsNewPortalAttribution(t *testing.T) {
	existing := map[string]any{"portal": "previous", "OAUTH_PROVIDER": "previous", "note": "keep"}
	for _, tc := range []struct {
		name     string
		metadata map[string]any
		storage  string
		want     map[string]any
	}{
		{name: "unspecified", want: existing},
		{
			name: "explicit provider", metadata: map[string]any{"oauth_provider": "next"},
			want: map[string]any{"oauth_provider": "next", "note": "keep"},
		},
		{
			name: "explicit portal clear", metadata: map[string]any{"portal": nil},
			want: map[string]any{"portal": nil, "note": "keep"},
		},
		{name: "storage authority", storage: "next", want: map[string]any{"note": "keep"}},
	} {
		t.Run(
			tc.name, func(t *testing.T) {
				storage := &metadataSetterStorage{Portal: tc.storage}
				target := &Auth{Storage: storage, Metadata: tc.metadata}
				if err := MergeExistingAuthMetadata(target, existing); err != nil {
					t.Fatal(err)
				}
				if !maps.Equal(target.Metadata, tc.want) || !maps.Equal(storage.metadata, tc.want) {
					t.Fatalf(
						"portal attribution = %v, storage metadata = %v; want %v", target.Metadata, storage.metadata,
						tc.want,
					)
				}
			},
		)
	}
}

func TestAuthCreationIntentIsExplicit(t *testing.T) {
	//lint:ignore SA1012 This assertion verifies the documented nil-context query contract.
	if HasAuthCreationIntent(nil) || HasAuthCreationIntent(context.Background()) {
		t.Fatal("creation intent should be absent by default")
	}
	//lint:ignore SA1012 This assertion verifies the documented nil-context normalization contract.
	if !HasAuthCreationIntent(WithAuthCreationIntent(nil)) {
		t.Fatal("creation intent marker was not preserved")
	}
}
