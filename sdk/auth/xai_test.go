package auth

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/xai"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
	"golang.org/x/oauth2"
)

func TestXAIAuthenticatorProviderAndRefreshLead(t *testing.T) {
	authenticator := NewXAIAuthenticator()
	if authenticator.Provider() != "xai" {
		t.Fatalf("Provider() = %q, want xai", authenticator.Provider())
	}
	lead := authenticator.RefreshLead()
	if lead == nil || *lead <= 0 {
		t.Fatalf("RefreshLead() = %v, want positive duration", lead)
	}
}

type xaiLoginFixture struct{ subject, email, token string }
type xaiLoginFixtureKey struct{}

func useXAILoginTransport(t *testing.T) {
	t.Helper()
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = discoveryRoundTripFunc(
		func(req *http.Request) (*http.Response, error) {
			fixture, ok := req.Context().Value(xaiLoginFixtureKey{}).(xaiLoginFixture)
			if !ok || req.URL.Host != "auth.x.ai" || req.URL.Scheme != "https" {
				return nil, fmt.Errorf("unexpected xAI request: %s", req.URL.Path)
			}
			var payload string
			switch req.URL.Path {
			case "/.well-known/openid-configuration":
				payload = `{"device_authorization_endpoint":"https://auth.x.ai/device","token_endpoint":"https://` +
					`auth.x.ai/token"}`
			case "/device":
				payload =
					`{"device_code":"fixture","user_code":"fixture","verification_uri":"https://auth.x.ai/verify"}`
			case "/token":
				claims, err := json.Marshal(map[string]string{"sub": fixture.subject, "email": fixture.email})
				if err != nil {
					return nil, err
				}
				id := "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".fixture"
				payload = fmt.Sprintf(
					`{"access_token":%q,"refresh_token":"fixture-refresh","id_token":%q,`+
						`"sub":"untrusted-response-field"}`,
					fixture.token,
					id,
				)
			default:
				return nil, fmt.Errorf("unexpected xAI request: %s", req.URL.Path)
			}
			return &http.Response{
				StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(payload)), Request: req,
			}, nil
		},
	)
}

func TestXAILoginUsesCallerHTTPClient(t *testing.T) {
	useXAILoginTransport(t)
	transport := http.DefaultTransport
	http.DefaultTransport = discoveryRoundTripFunc(
		func(*http.Request) (*http.Response, error) {
			return nil, errors.New("login ignored the caller's HTTP client")
		},
	)
	client := &http.Client{Transport: transport}
	ctx := context.WithValue(t.Context(), oauth2.HTTPClient, client)
	ctx = context.WithValue(ctx, xaiLoginFixtureKey{}, xaiLoginFixture{"fixture-id", "", "synthetic-access"})
	record, err := NewXAIAuthenticator().Login(ctx, &config.Config{}, &LoginOptions{NoBrowser: true})
	if err != nil || record.Metadata["sub"] != "fixture-id" {
		t.Fatalf("device login with caller client failed: %v", err)
	}
	if client.CheckRedirect != nil || client.Timeout != 0 {
		t.Fatal("login changed the shared caller client")
	}
}

func TestXAILoginPersistence(t *testing.T) {
	useXAILoginTransport(t)
	const email = "fixture@example.invalid"
	dir := t.TempDir()
	store := NewFileTokenStore()
	store.SetBaseDir(t.TempDir())
	manager := NewManager(store, NewXAIAuthenticator())
	cfg := &config.Config{AuthDir: dir}
	names := map[string]string{
		"owner-a": xai.CredentialFileName("owner-a"),
		"owner-b": xai.CredentialFileName("owner-b"),
	}
	legacy := filepath.Join(dir, "xai-"+email+".json")
	unknown := []byte(
		`{"type":"xai","auth_kind":"oauth","access_token":"synthetic-old","email":"` +
			email + `","disabled":true,"prefix":"old"}`,
	)
	if err := os.WriteFile(legacy, unknown, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range []xaiLoginFixture{
		{"owner-a", email, "a-first"}, {"owner-b", email, "b-first"}, {"owner-a", "", "a-renewed"},
	} {
		ctx := context.WithValue(t.Context(), xaiLoginFixtureKey{}, fixture)
		record, path, err := manager.Login(ctx, "xai", cfg, &LoginOptions{NoBrowser: true})
		name := names[fixture.subject]
		if err != nil || path != filepath.Join(
			dir, name,
		) || record.ID != name || record.FileName != name || record.Disabled {
			t.Fatalf("login did not select the independent credential: path=%q err=%v", path, err)
		}
	}
	for subject, token := range map[string]string{"owner-a": "a-renewed", "owner-b": "b-first"} {
		metadata, err := xai.ReadCredentialMetadata(filepath.Join(dir, names[subject]))
		if err != nil || xai.StoredSubject(metadata) != subject || metadata["access_token"] != token ||
			metadata["disabled"] != false {
			t.Fatalf("saved credential did not preserve owner %s and latest token: %v", subject, err)
		}
	}
	if after, err := os.ReadFile(legacy); err != nil || !bytes.Equal(after, unknown) {
		t.Fatal("email-only legacy record changed")
	}
}

func TestXAILoginReusesProvenLegacyAcrossConcurrentLogins(t *testing.T) {
	useXAILoginTransport(t)
	const subject = "fixture-owner"
	const name = "xai-fixture-old@example.invalid.json"
	dir := t.TempDir()
	legacy := filepath.Join(dir, name)
	if err := os.WriteFile(
		legacy,
		[]byte((`{"type":"xai","auth_kind":"oauth","sub":"fixture-owner","email":"fixture-old@example.invalid",` +
			`"access_token":"synthetic-old","refresh_token":"previous","disabled":true,"prefix":"saved-prefix",` +
			`"proxy_url":"direct","weight":3,"fixture_setting":true}`)),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	store := NewFileTokenStore()
	store.SetBaseDir(dir)
	manager := NewManager(store, NewXAIAuthenticator())
	cfg := &config.Config{AuthDir: dir}
	done := make(chan error, 2)
	for _, fixture := range []xaiLoginFixture{
		{subject, "fixture-new@example.invalid", "synthetic-a"}, {subject, "", "synthetic-b"},
	} {
		go func() {
			ctx := context.WithValue(t.Context(), xaiLoginFixtureKey{}, fixture)
			record, path, err := manager.Login(ctx, "xai", cfg, &LoginOptions{NoBrowser: true})
			if err == nil &&
				(path != legacy || record.ID != name || record.FileName != name ||
					!record.Disabled || record.Prefix != "saved-prefix" || record.ProxyURL != "direct") {
				err = errors.New("legacy identity and settings were not reused")
			}
			done <- err
		}()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	records, err := store.List(t.Context())
	if err != nil || len(records) != 1 || records[0].ID != name || !records[0].Disabled ||
		records[0].Metadata["fixture_setting"] != true || records[0].Metadata["refresh_token"] != "fixture-refresh" ||
		!strings.HasPrefix(
			records[0].Metadata["access_token"].(string), "synthetic-",
		) || records[0].Metadata["access_token"] == "synthetic-old" {
		t.Fatalf("legacy persistence did not retain settings and rotate tokens: %v", err)
	}
}

func TestXAILoginLeavesConflictingFilesUntouched(t *testing.T) {
	useXAILoginTransport(t)
	const email = "fixture@example.invalid"
	const subject = "fixture-owner"
	const legacyName = "xai-" + email + ".json"
	canonicalName := xai.CredentialFileName(subject)
	old := `{"type":"xai","auth_kind":"oauth","sub":"fixture-owner","email":"` +
		email + `","access_token":"synthetic-old"}`
	for name, originals := range map[string]map[string]string{
		"legacy read failure":        {legacyName: `{invalid`},
		"multiple proven old owners": {legacyName: old, "xai-fixture-owner.json": old},
		"occupied current name":      {canonicalName: strings.Replace(old, subject, "other-owner", 1)},
		"current and predecessor":    {canonicalName: old, legacyName: old},
	} {
		t.Run(
			name, func(t *testing.T) {
				dir := t.TempDir()
				for file, raw := range originals {
					if err := os.WriteFile(filepath.Join(dir, file), []byte(raw), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				manager := NewManager(NewFileTokenStore(), NewXAIAuthenticator())
				ctx := context.WithValue(
					t.Context(), xaiLoginFixtureKey{}, xaiLoginFixture{subject, email, "synthetic-new"},
				)
				if _, path, err := manager.Login(
					ctx, "xai", &config.Config{AuthDir: dir}, &LoginOptions{NoBrowser: true},
				); err == nil || path != "" {
					t.Fatal("conflicting login published a credential")
				}
				entries, err := os.ReadDir(dir)
				if err != nil {
					t.Fatal(err)
				}
				for _, entry := range entries {
					if filepath.Ext(entry.Name()) != ".json" {
						continue
					}
					if raw, err := os.ReadFile(
						filepath.Join(
							dir, entry.Name(),
						),
					); err != nil || string(raw) != originals[entry.Name()] {
						t.Fatalf("credential %q was created or changed: %v", entry.Name(), err)
					}
					delete(originals, entry.Name())
				}
				if len(originals) != 0 {
					t.Fatal("conflicting login removed a credential")
				}
			},
		)
	}
}

type xaiIncompleteStore struct {
	recordingManagerStore
	err  error
	name string
}

func (s *xaiIncompleteStore) Save(ctx context.Context, record *coreauth.Auth) (string, error) {
	if !coreauth.HasAuthCreationIntent(ctx) {
		return "", errors.New("missing credential creation intent")
	}
	s.name = record.FileName
	return "", s.err
}

func TestXAILoginIncompleteStoreDoesNotAdoptLegacy(t *testing.T) {
	useXAILoginTransport(t)
	const subject = "fixture-owner"
	const email = "fixture@example.invalid"
	dir := t.TempDir()
	legacy := filepath.Join(dir, "xai-"+email+".json")
	original := []byte(
		`{"type":"xai","auth_kind":"oauth","sub":"fixture-owner","email":"` +
			email + `","access_token":"synthetic-old"}`,
	)
	if err := os.WriteFile(legacy, original, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, saveErr := range []error{errors.New("synthetic save error"), nil} {
		store := &xaiIncompleteStore{err: saveErr}
		manager := NewManager(store, NewXAIAuthenticator())
		ctx := context.WithValue(t.Context(), xaiLoginFixtureKey{}, xaiLoginFixture{subject, email, "synthetic-new"})
		_, path, err := manager.Login(ctx, "xai", &config.Config{AuthDir: dir}, &LoginOptions{NoBrowser: true})
		if err == nil || (saveErr != nil && !errors.Is(
			err, saveErr,
		)) || path != "" || store.name != xai.CredentialFileName(subject) {
			t.Fatalf("incomplete backend save was accepted or selected the legacy name: %v", err)
		}
		if after, err := os.ReadFile(legacy); err != nil || !bytes.Equal(after, original) {
			t.Fatal("incomplete backend save changed the legacy credential")
		}
	}
}
