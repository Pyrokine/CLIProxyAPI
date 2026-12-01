package xai

import (
	"encoding/base64"
	"path/filepath"
	"strings"
	"testing"

	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestCredentialFileNameSubject(t *testing.T) {
	subject := strings.Repeat("../A?", 100)
	name := CredentialFileName(subject)
	if name != CredentialFileName(" "+subject+" ") || name == CredentialFileName(strings.ToLower(subject)) {
		t.Fatal("subject filename was unstable or treated a case-sensitive subject as equivalent")
	}
	if filepath.Base(name) != name || filepath.Ext(name) != ".json" || len(name) != len("xai-sub-")+64+len(".json") {
		t.Fatalf("unsafe or unexpected credential name %q", name)
	}
	if first, second := CredentialFileName(""), CredentialFileName(""); first == second || !strings.HasPrefix(
		first, "xai-unidentified-",
	) {
		t.Fatal("unidentified authorizations reused a credential name")
	}
}

func TestLoginSubjectUsesDeviceIDToken(t *testing.T) {
	const claims = `{"email":"fixture@example.invalid","sub":"verified-owner"}`
	bundle := &AuthBundle{
		TokenData: TokenData{
			IDToken: "e30." + base64.RawURLEncoding.EncodeToString([]byte(claims)) + ".fixture",
			Subject: "unverified-sub", Email: "unverified@example.invalid", AccessToken: "synthetic-access",
		},
	}
	service := &Auth{}
	if _, err := service.CreateLoginRecord(bundle); err == nil {
		t.Fatal("bundle outside the device exchange was accepted")
	}
	bundle.deviceExchange = true
	record, err := service.CreateLoginRecord(bundle)
	if err != nil {
		t.Fatal(err)
	}
	if subject, ok := LoginSubject(record); !ok || subject != "verified-owner" ||
		record.Metadata["email"] != "fixture@example.invalid" {
		t.Fatal("device ID token did not determine login identity")
	}
	if record.FileName != CredentialFileName("verified-owner") {
		t.Fatal("filename did not follow the authenticated owner")
	}
	fake := &coreauth.Auth{Provider: "xai", Metadata: record.Metadata}
	if _, ok := LoginSubject(fake); ok {
		t.Fatal("metadata alone vouched for a login")
	}
	record.Metadata["sub"] = "unverified-sub"
	if _, ok := LoginSubject(record); ok || StoredSubject(record.Metadata) != "" {
		t.Fatal("conflicting token and metadata were accepted")
	}
}
