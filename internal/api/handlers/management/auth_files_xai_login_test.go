package management

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/xai"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	sdkAuth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/gin-gonic/gin"
)

type xaiManagementFixture struct {
	subject, email, access string
	release                <-chan struct{}
}

func useXAIManagementTransport(t *testing.T, fixtures map[string]xaiManagementFixture) {
	t.Helper()
	isolateDevinOAuthSessions(t)
	old := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = old })
	http.DefaultTransport = roundTripFunc(
		func(req *http.Request) (*http.Response, error) {
			info := coreauth.GetRequestInfo(req.Context())
			if info == nil || req.URL.Host != "auth.x.ai" || req.URL.Scheme != "https" {
				return nil, fmt.Errorf("unexpected xAI request: %s", req.URL.Path)
			}
			fixture, ok := fixtures[info.Headers.Get("X-Synthetic-Login")]
			if !ok {
				return nil, fmt.Errorf("missing xAI login fixture")
			}
			var payload string
			switch req.URL.Path {
			case "/.well-known/openid-configuration":
				payload = (`{"device_authorization_endpoint":"https://auth.x.ai/device","token_endpoint":"https://` +
					`auth.x.ai/token"}`)
			case "/device":
				payload = ((`{"device_code":"fixture","user_code":"fixture",` +
					`"verification_uri":"https://auth.x.ai/verify",`) +
					`"expires_in":15}`)
			case "/token":
				if fixture.release != nil {
					select {
					case <-fixture.release:
					case <-req.Context().Done():
						return nil, req.Context().Err()
					}
				}
				claims, err := json.Marshal(map[string]string{"sub": fixture.subject, "email": fixture.email})
				if err != nil {
					return nil, err
				}
				id := "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".fixture"
				payload = fmt.Sprintf(
					`{"access_token":%q,"refresh_token":"synthetic-refresh","id_token":%q,"sub":"untrusted-claim"}`,
					fixture.access, id,
				)
			default:
				return nil, fmt.Errorf("unexpected xAI endpoint: %s", req.URL.Path)
			}
			return &http.Response{
				StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(payload)), Request: req,
			}, nil
		},
	)
}

func newXAIManagementRouter(t *testing.T, dir string, withManager bool) (*Handler, *gin.Engine) {
	t.Helper()
	store := sdkAuth.NewFileTokenStore()
	store.SetBaseDir(dir)
	var manager *coreauth.Manager
	if withManager {
		manager = coreauth.NewManager(store, nil, nil)
		if err := manager.Load(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: dir}, manager, withTokenStore(store))
	t.Cleanup(func() { _ = h.Close() })
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/xai-auth-url", h.RequestXAIToken)
	router.POST("/oauth/start", h.StartOAuth)
	return h, router
}

func startXAIManagementLogin(
	t *testing.T,
	router http.Handler,
	fixture string,
	target *coreauth.Auth,
	wantHTTP int,
) string {
	t.Helper()
	request := httptest.NewRequest(http.MethodGet, "/xai-auth-url?sub=browser-claim", nil)
	if target != nil {
		payload, err := json.Marshal(
			map[string]string{
				"provider": "xai", "nonce": "synthetic-nonce", "name": target.FileName,
				"auth_index": target.EnsureIndex(),
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		request = httptest.NewRequest(http.MethodPost, "/oauth/start", bytes.NewReader(payload))
	}
	request.Header.Set("X-Synthetic-Login", fixture)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	if recorder.Code != wantHTTP {
		t.Fatalf("xAI OAuth start status=%d, want %d: %s", recorder.Code, wantHTTP, recorder.Body)
	}
	if wantHTTP != http.StatusOK {
		return ""
	}
	var response struct{ State string }
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil || response.State == "" {
		t.Fatalf("missing OAuth session: %v", err)
	}
	return response.State
}

func waitXAIManagementLogin(t *testing.T, state, wantError string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, status, complete, ok := getOAuthSessionDetails(state)
		if ok && (complete || status != "") {
			if wantError == "" && !complete || wantError != "" && (complete || !strings.Contains(status, wantError)) {
				t.Fatalf("OAuth completed=%v status=%q, want error %q", complete, status, wantError)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("xAI OAuth did not complete")
}

func TestXAIManagementLoginKeepsIndependentSubjects(t *testing.T) {
	const email = "fixture@example.invalid"
	release := make(chan struct{})
	useXAIManagementTransport(
		t, map[string]xaiManagementFixture{
			"a":       {subject: "owner-a", email: email, access: "synthetic-a", release: release},
			"b":       {subject: "owner-b", email: email, access: "synthetic-b", release: release},
			"a-again": {subject: "owner-a", access: "synthetic-a-again"},
		},
	)
	dir := t.TempDir()
	legacy := "xai-" + email + ".json"
	oldPath := filepath.Join(dir, legacy)
	if err := os.WriteFile(
		oldPath,
		[]byte(`{"type":"xai","auth_kind":"oauth","sub":"owner-a","email":"`+
			email+`","access_token":"synthetic-old","disabled":true,"prefix":"saved-prefix","weight":3}`),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	h, router := newXAIManagementRouter(t, dir, true)
	a := startXAIManagementLogin(t, router, "a", nil, http.StatusOK)
	b := startXAIManagementLogin(t, router, "b", nil, http.StatusOK)
	close(release)
	waitXAIManagementLogin(t, a, "")
	waitXAIManagementLogin(t, b, "")
	waitXAIManagementLogin(t, startXAIManagementLogin(t, router, "a-again", nil, http.StatusOK), "")
	other := xai.CredentialFileName("owner-b")
	for _, expected := range []struct {
		name, subject, token, prefix string
		disabled                     bool
	}{
		{legacy, "owner-a", "synthetic-a-again", "saved-prefix", true},
		{other, "owner-b", "synthetic-b", "", false},
	} {
		path := filepath.Join(dir, expected.name)
		metadata, err := xai.ReadCredentialMetadata(path)
		current, ok := h.authManager.GetByID(expected.name)
		if err != nil ||
			xai.StoredSubject(metadata) != expected.subject || metadata["access_token"] != expected.token ||
			metadata["disabled"] != expected.disabled || !ok || current.Disabled != expected.disabled ||
			current.Prefix != expected.prefix ||
			current.Metadata["access_token"] != expected.token ||
			current.Attributes[coreauth.AttributePath] != path {
			t.Fatalf("subject %q did not keep its file, settings and published identity: %v", expected.subject, err)
		}
	}
	if len(h.authManager.List()) != 2 {
		t.Fatal("xAI login published a duplicate identity")
	}
	if _, err := os.Lstat(filepath.Join(dir, xai.CredentialFileName("owner-a"))); !os.IsNotExist(err) {
		t.Fatal("proven predecessor was renamed or duplicated")
	}
}

func TestXAIManagementTargetedReloginChecksOwnerAndVersion(t *testing.T) {
	const email = "fixture@example.invalid"
	const name = "selected-xai.json"
	for _, test := range []struct {
		name, oldSubject, newSubject, wantError string
		staleFile, staleGeneration              bool
		wantHTTP                                int
	}{
		{name: "matching", oldSubject: "fixture-owner", newSubject: "fixture-owner", wantHTTP: http.StatusOK},
		{
			name: "other subject same email", oldSubject: "fixture-owner", newSubject: "other-owner",
			wantHTTP: http.StatusOK, wantError: "does not match",
		},
		{name: "email only", newSubject: "fixture-owner", wantHTTP: http.StatusConflict},
		{
			name: "stale file", oldSubject: "fixture-owner", newSubject: "fixture-owner", staleFile: true,
			wantHTTP: http.StatusOK, wantError: "credential changed",
		},
		{
			name: "stale generation", oldSubject: "fixture-owner", newSubject: "fixture-owner", staleGeneration: true,
			wantHTTP: http.StatusOK, wantError: "credential changed",
		},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				release := make(chan struct{})
				useXAIManagementTransport(
					t, map[string]xaiManagementFixture{
						"selected": {subject: test.newSubject, email: email, access: "synthetic-new", release: release},
					},
				)
				dir := t.TempDir()
				path := filepath.Join(dir, name)
				original := []byte(fmt.Sprintf(
					(`{"type":"xai","auth_kind":"oauth","sub":%q,"email":%q,"access_token":"synthetic-before",` +
						`"disabled":true,"prefix":"old"}`),
					test.oldSubject,
					email,
				))
				if err := os.WriteFile(path, original, 0o600); err != nil {
					t.Fatal(err)
				}
				h, router := newXAIManagementRouter(t, dir, true)
				target, ok := h.authManager.GetByID(name)
				if !ok {
					t.Fatal("selected credential was not loaded")
				}
				state := startXAIManagementLogin(t, router, "selected", target, test.wantHTTP)
				if test.staleFile {
					original = bytes.Replace(original, []byte(`"prefix":"old"`), []byte(`"prefix":"newer"`), 1)
					if err := os.WriteFile(path, original, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if test.staleGeneration {
					updated, err := h.authManager.Register(coreauth.WithSkipPersist(t.Context()), target.Clone())
					if err != nil || updated.Generation == target.Generation {
						t.Fatalf("could not replace target generation: %v", err)
					}
				}
				close(release)
				if state != "" {
					waitXAIManagementLogin(t, state, test.wantError)
				}
				if test.wantHTTP != http.StatusOK || test.wantError != "" {
					if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, original) {
						t.Fatal("rejected targeted login changed the selected file")
					}
				} else {
					current, ok := h.authManager.GetByID(name)
					if !ok || current.Generation == target.Generation || !current.Disabled ||
						current.Prefix != "old" || current.Metadata["access_token"] != "synthetic-new" {
						t.Fatal("selected file did not publish the new token and old settings")
					}
				}
				if _, err := os.Lstat(
					filepath.Join(
						dir, xai.CredentialFileName(test.newSubject),
					),
				); !os.IsNotExist(err) {
					t.Fatal("targeted login created an independent file")
				}
			},
		)
	}
}

func TestXAIManagementLoginKeepsFileOnReadAndWriteFailure(t *testing.T) {
	const email = "fixture@example.invalid"
	const subject = "fixture-owner"
	for _, mode := range []string{"read", "write", "replaced before save"} {
		t.Run(
			mode, func(t *testing.T) {
				useXAIManagementTransport(
					t,
					map[string]xaiManagementFixture{"login": {subject: subject, email: email, access: "synthetic-new"}},
				)
				dir := t.TempDir()
				path := filepath.Join(dir, "xai-"+email+".json")
				original := []byte(
					`{"type":"xai","auth_kind":"oauth","sub":"fixture-owner","email":"` +
						email + `","access_token":"synthetic-before","disabled":true}`,
				)
				if mode == "read" {
					original = []byte(`{invalid`)
				}
				if err := os.WriteFile(path, original, 0o600); err != nil {
					t.Fatal(err)
				}
				h, router := newXAIManagementRouter(t, dir, mode == "write")
				expected := original
				wantError := "Failed to save token"
				switch mode {
				case "write":
					h.SetPostAuthHook(
						func(_ context.Context, record *coreauth.Auth) error {
							record.Metadata["synthetic_marshal_error"] = make(chan int)
							return nil
						},
					)
				case "replaced before save":
					expected = bytes.Replace(original, []byte(subject), []byte("other-owner"), 1)
					h.SetPostAuthHook(
						func(context.Context, *coreauth.Auth) error {
							return os.WriteFile(
								path, expected, 0o600,
							)
						},
					)
					wantError = "credential changed"
				}
				waitXAIManagementLogin(t, startXAIManagementLogin(t, router, "login", nil, http.StatusOK), wantError)
				if after, err := os.ReadFile(path); err != nil || !bytes.Equal(after, expected) {
					t.Fatalf("failed save modified a credential: %v", err)
				}
				if _, err := os.Lstat(filepath.Join(dir, xai.CredentialFileName(subject))); !os.IsNotExist(err) {
					t.Fatal("failed save created a new credential")
				}
				if mode == "write" {
					current, ok := h.authManager.GetByID(filepath.Base(path))
					if !ok || current.Metadata["access_token"] != "synthetic-before" {
						t.Fatal("failed save was published to the runtime")
					}
				}
			},
		)
	}
}
