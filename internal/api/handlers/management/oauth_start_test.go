package management

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	sdkAuth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestStartOAuthTargetedDevinCommit(t *testing.T) {
	for _, scenario := range []struct {
		name            string
		proxy           *string
		wrongUser       bool
		staleFile       bool
		staleGeneration bool
		wantStatus      string
	}{
		{name: "omission retains selected account proxy"},
		{
			name:  "explicit override stays in the selected account",
			proxy: new("http://fixture-user:fixture-private@proxy.example.test:8800"),
		},
		{name: "explicit empty returns to global proxy", proxy: new("")},
		{
			name: "different account leaves credential unchanged", proxy: new("direct"), wrongUser: true,
			wantStatus: "Authorized account does not match",
		},
		{
			name: "concurrent file change remains intact", proxy: new("direct"), staleFile: true,
			wantStatus: "Selected credential changed",
		},
		{
			name: "replaced generation rejects old login", proxy: new("direct"), staleGeneration: true,
			wantStatus: "Selected credential changed",
		},
	} {
		t.Run(
			scenario.name, func(t *testing.T) {
				const globalProxy = "http://global.example.test:8080"
				const previousProxy = "http://original.example.test:8888"
				const nonce = "fixture-nonce"
				const credential = "selected.json"
				isolateDevinOAuthSessions(t)
				authDir := t.TempDir()
				path := filepath.Join(authDir, credential)
				original := []byte(
					(`{"type":"devin","auth_kind":"oauth",` +
						`"api_key":"devin-session-token$fixture-before",` +
						`"user_id":"fixture-owner","prefix":"existing","proxy_url":"`) + previousProxy + `"}`,
				)
				if err := os.WriteFile(path, original, 0o600); err != nil {
					t.Fatal(err)
				}
				fileStore := sdkAuth.NewFileTokenStore()
				fileStore.SetBaseDir(authDir)
				manager := coreauth.NewManager(fileStore, nil, nil)
				if err := manager.Load(t.Context()); err != nil {
					t.Fatal(err)
				}
				target, ok := manager.GetByID(credential)
				if !ok {
					t.Fatal("synthetic target was not loaded")
				}
				cfg := &config.Config{AuthDir: authDir, Port: 8317}
				cfg.ProxyURL = globalProxy
				h := NewHandlerWithoutConfigFilePath(cfg, manager, withTokenStore(fileStore))
				t.Cleanup(func() { _ = h.Close() })
				oldFactory := newDevinOAuthService
				t.Cleanup(func() { newDevinOAuthService = oldFactory })
				var selectedProxy string
				newDevinOAuthService = func(flowCfg *config.Config) devinOAuthService {
					selectedProxy = flowCfg.ProxyURL
					return &fakeDevinOAuthService{
						create: func(context.Context, string) (*coreauth.Auth, error) {
							userID := "fixture-owner"
							if scenario.wrongUser {
								userID = "fixture-other"
							}
							return &coreauth.Auth{
								ID: "do-not-create.json", FileName: "do-not-create.json", Provider: "devin",
								Metadata: map[string]any{
									"type": "devin", "auth_kind": "oauth", "user_id": userID,
									"api_key": "devin-session-token$fixture-after",
								},
							}, nil
						},
					}
				}
				router := newDevinOAuthTestRouter(h)
				router.POST("/oauth/start", h.StartOAuth)
				body := map[string]any{
					"provider": "devin", "name": credential, "auth_index": target.EnsureIndex(), "nonce": nonce,
				}
				if scenario.proxy != nil {
					body["proxy_url"] = *scenario.proxy
				}
				payload, err := json.Marshal(body)
				if err != nil {
					t.Fatal(err)
				}
				recorder := httptest.NewRecorder()
				router.ServeHTTP(
					recorder, httptest.NewRequest(http.MethodPost, "/oauth/start", bytes.NewReader(payload)),
				)
				if recorder.Code != http.StatusOK || strings.Contains(recorder.Body.String(), "fixture-private") {
					t.Fatalf("start response = %d %s", recorder.Code, recorder.Body)
				}
				state, _ := decodeDevinOAuthResponse(t, recorder)["state"].(string)
				wantStoredProxy, wantSelectedProxy := previousProxy, previousProxy
				if scenario.proxy != nil {
					wantStoredProxy, wantSelectedProxy = *scenario.proxy, *scenario.proxy
					if wantSelectedProxy == "" {
						wantSelectedProxy = globalProxy
					}
				}
				if selectedProxy != wantSelectedProxy || h.configSnapshot().ProxyURL != globalProxy {
					t.Fatal("selected proxy changed the global configuration or did not reach the OAuth service")
				}
				if scenario.staleGeneration {
					updated, err := manager.Register(coreauth.WithSkipPersist(t.Context()), target.Clone())
					if err != nil || updated.Generation == target.Generation {
						t.Fatalf("replace fixture generation: %v", err)
					}
				}
				if scenario.staleFile {
					original = bytes.Replace(original, []byte(`"prefix":"existing"`), []byte(`"prefix":"newer"`), 1)
					if err := os.WriteFile(path, original, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				callbackBody, err := json.Marshal(
					map[string]string{
						"provider": "devin", "state": state, "code": "fixture-code",
					},
				)
				if err != nil {
					t.Fatal(err)
				}
				callback := func(proof string) *httptest.ResponseRecorder {
					t.Helper()
					result := httptest.NewRecorder()
					req := httptest.NewRequest(http.MethodPost, "/oauth-callback", bytes.NewReader(callbackBody))
					req.Header.Set("Content-Type", "application/json")
					req.Header.Set(oauthNonceHeader, proof)
					router.ServeHTTP(result, req)
					return result
				}
				if result := callback("different-nonce"); result.Code < http.StatusBadRequest {
					t.Fatalf("callback accepted a different initiator: %d", result.Code)
				}
				if result := callback(nonce); result.Code != http.StatusOK {
					t.Fatalf("callback = %d %s", result.Code, result.Body)
				}
				if scenario.wantStatus == "" {
					waitForDevinOAuthCompletion(t, state)
				} else {
					deadline := time.Now().Add(3 * time.Second)
					for {
						_, status, complete, ok := getOAuthSessionDetails(state)
						if !ok || complete || time.Now().After(deadline) {
							t.Fatalf("expected rejected login, got %q", status)
						}
						if status != "" {
							if !strings.Contains(status, scenario.wantStatus) {
								t.Fatalf("status = %q, want %q", status, scenario.wantStatus)
							}
							break
						}
						time.Sleep(10 * time.Millisecond)
					}
				}
				persisted, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				if scenario.wantStatus != "" {
					if !bytes.Equal(persisted, original) {
						t.Fatal("failed re-login modified the selected credential")
					}
				} else {
					var metadata map[string]any
					if err := json.Unmarshal(
						persisted, &metadata,
					); err != nil || metadata["proxy_url"] != wantStoredProxy ||
						metadata["prefix"] != "existing" || metadata["api_key"] != "devin-session-token$fixture-after" {
						t.Fatalf("targeted credential settings were not preserved: %v", err)
					}
					updated, ok := manager.GetByID(credential)
					if !ok || updated.Generation == target.Generation || updated.ProxyURL != wantStoredProxy {
						t.Fatal("targeted token update did not reach the runtime credential")
					}
				}
				poll := httptest.NewRequest(http.MethodGet, "/get-auth-status?state="+state, nil)
				poll.Header.Set(oauthNonceHeader, nonce)
				receiptResponse := httptest.NewRecorder()
				router.ServeHTTP(receiptResponse, poll)
				receipt := decodeDevinOAuthResponse(t, receiptResponse)
				if receiptResponse.Code != http.StatusOK || strings.Contains(
					receiptResponse.Body.String(), "fixture-private",
				) ||
					strings.Contains(receiptResponse.Body.String(), "fixture-after") {
					t.Fatalf("targeted login status did not preserve the redacted contract: %d", receiptResponse.Code)
				}
				if scenario.wantStatus == "" {
					identity, ok := receipt["credential"].(map[string]any)
					if !ok ||
						receipt["saved"] != true || receipt["adopted"] != true || identity["auth_id"] != credential ||
						identity["name"] != credential ||
						identity["auth_index"] != target.EnsureIndex() ||
						identity["generation"] == nil {
						t.Fatal("targeted status did not return the published credential identity")
					}
				} else if receipt["credential"] != nil || receipt["saved"] != nil {
					t.Fatal("failed re-login published a success receipt")
				}
				if _, err := os.Stat(filepath.Join(authDir, "do-not-create.json")); !os.IsNotExist(err) {
					t.Fatal("targeted login created an unrelated credential")
				}
			},
		)
	}
}

func TestStartOAuthRejectsInvalidOptionsBeforeProvider(t *testing.T) {
	h := NewHandlerWithoutConfigFilePath(&config.Config{}, nil, withEnvSecret(""))
	t.Cleanup(func() { _ = h.Close() })
	router := newDevinOAuthTestRouter(h)
	router.POST("/oauth/start", h.StartOAuth)
	for _, scenario := range []struct {
		path string
		body string
		code int
	}{
		{"/oauth/start", `{"provider":"devin","proxy_url":"http://fixture.example.test"}`, http.StatusBadRequest},
		{
			"/oauth/start",
			`{"provider":"devin","nonce":"fixture","proxy_url":"http://fixture-private@proxy.example.test:65536"}`,
			http.StatusBadRequest,
		},
		{
			"/oauth/start?proxy_url=http://fixture-private@proxy.example.test",
			`{"provider":"devin","nonce":"fixture"}`, http.StatusBadRequest,
		},
		{"/oauth/start", `{"provider":"devin","nonce":"fixture","proxy_url":null}`, http.StatusBadRequest},
		{
			"/oauth/start", `{"provider":"qwen","nonce":"fixture","name":"unsupported.json"}`,
			http.StatusUnprocessableEntity,
		},
		{"/oauth/start", `{"provider":"gemini-cli","nonce":"fixture","name":"missing.json"}`, http.StatusConflict},
	} {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, scenario.path, strings.NewReader(scenario.body)))
		if rec.Code != scenario.code || strings.Contains(rec.Body.String(), "fixture-private") {
			t.Errorf("invalid request status = %d, want %d; body %s", rec.Code, scenario.code, rec.Body)
		}
	}
}
