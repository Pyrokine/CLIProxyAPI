package management

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/copilot"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/quota"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	sdkAuth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/auth"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

type copilotManagementTransport func(*http.Request) (*http.Response, error)

func (f copilotManagementTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func copilotManagementResponse(req *http.Request, body string) *http.Response {
	return &http.Response{
		StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req,
	}
}

func TestCopilotManagementDeviceLoginIsBoundToInitiatorAndPersistsOnlyAfterApproval(t *testing.T) {
	t.Setenv(copilot.OAuthClientIDEnv, "registered-app-fixture")
	dir := t.TempDir()
	manager := coreauth.NewManager(nil, nil, nil)
	h := NewHandlerWithoutConfigFilePath(
		&config.Config{AuthDir: dir}, manager, withTokenStore(sdkAuth.NewFileTokenStore()),
	)
	t.Cleanup(func() { _ = h.Close() })
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.GET("/copilot-auth-url", h.RequestCopilotToken)
	router.POST("/oauth/start", h.StartOAuth)
	router.GET("/get-auth-status", h.GetAuthStatus)
	router.DELETE("/cancel-auth", h.CancelAuthSession)
	const nonce = "fixture-copilot-initiator"
	polling, approve := make(chan struct{}, 1), make(chan struct{})
	stopped := make(chan struct{}, 1)
	var accountID atomic.Int64
	accountID.Store(123)
	roundTrip := copilotManagementTransport(
		func(r *http.Request) (*http.Response, error) {
			switch r.URL.String() {
			case "https://github.com/login/device/code":
				if err := r.ParseForm(); err != nil || r.Form.Get("client_id") != "registered-app-fixture" ||
					r.Header.Get("Authorization") != "" {
					return nil, fmt.Errorf("unexpected fixture request for device authorization")
				}
				return copilotManagementResponse(
					r,
					(`{"device_code":"server-only-device-fixture","user_code":"USER-FIX",` +
						`"verification_uri":"https://github.com/login/device","expires_in":15,"interval":1}`),
				), nil
			case "https://github.com/login/oauth/access_token":
				if err := r.ParseForm(); err != nil || r.Form.Get("device_code") != "server-only-device-fixture" ||
					r.Header.Get("Authorization") != "" {
					return nil, fmt.Errorf("unexpected fixture request for device poll")
				}
				polling <- struct{}{}
				select {
				case <-approve:
					return copilotManagementResponse(r, `{"access_token":"github-grant-fixture"}`), nil
				case <-r.Context().Done():
					stopped <- struct{}{}
					return nil, r.Context().Err()
				case <-t.Context().Done():
					return nil, t.Context().Err()
				}
			case "https://api.github.com/user":
				if r.Header.Get("Authorization") != "Bearer github-grant-fixture" {
					return nil, fmt.Errorf("missing fixture grant for account lookup")
				}
				return copilotManagementResponse(
					r, fmt.Sprintf(`{"id":%d,"login":"fixture-account"}`, accountID.Load()),
				), nil
			case "https://api.github.com/copilot_internal/v2/token":
				if r.Header.Get("Authorization") != "Bearer github-grant-fixture" {
					return nil, fmt.Errorf("missing fixture grant for exchange")
				}
				return copilotManagementResponse(
					r, fmt.Sprintf(
						(`{"token":"inference-secret-fixture","expires_at":%d,"endpoints":{"api":"https://`+
							`api.individual.githubcopilot.com"}}`),
						time.Now().Add(time.Hour).Unix(),
					),
				), nil
			default:
				return nil, fmt.Errorf("unexpected fixture destination")
			}
		},
	)
	request := func(method, path, proof string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, nil).WithContext(util.WithRoundTripper(t.Context(), roundTrip))
		if proof != "" {
			r.Header.Set(oauthNonceHeader, proof)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		return w
	}
	start := func() string {
		t.Helper()
		w := request(http.MethodGet, "/copilot-auth-url", nonce)
		state := gjson.GetBytes(w.Body.Bytes(), "state").String()
		if w.Code != http.StatusOK || state == "" || gjson.GetBytes(w.Body.Bytes(), "flow").String() != "device" ||
			gjson.GetBytes(w.Body.Bytes(), "user_code").String() != "USER-FIX" || bytes.Contains(
			w.Body.Bytes(), []byte("server-only-device-fixture"),
		) {
			t.Fatalf("invalid device login response: %d %s", w.Code, w.Body.Bytes())
		}
		select {
		case <-polling:
		case <-time.After(4 * time.Second):
			t.Fatal("authorization poll did not reach fixture upstream")
		}
		return state
	}
	cancelState := start()
	if w := request(http.MethodGet, "/get-auth-status?state="+cancelState, "other-nonce"); w.Code < 400 {
		t.Fatal("a different initiator could inspect the authorization state")
	}
	if w := request(
		http.MethodDelete, "/cancel-auth?state="+cancelState, nonce,
	); w.Code != http.StatusOK || !gjson.GetBytes(w.Body.Bytes(), "cancelled").Bool() {
		t.Fatalf("authorized cancellation did not stop the session: %d %s", w.Code, w.Body.Bytes())
	}
	select {
	case <-stopped:
	case <-time.After(3 * time.Second):
		t.Fatal("management cancellation did not cancel upstream polling")
	}
	file := filepath.Join(dir, "copilot-123.json")
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("cancelled authorization wrote a credential: %v", err)
	}
	state := start()
	close(approve)
	deadline := time.Now().Add(4 * time.Second)
	for {
		w := request(http.MethodGet, "/get-auth-status?state="+state, nonce)
		phase := gjson.GetBytes(w.Body.Bytes(), "phase").String()
		if phase == "success" {
			if bytes.Contains(w.Body.Bytes(), []byte("-fixture")) {
				t.Fatal("status returned credential material")
			}
			break
		}
		if phase == "error" || time.Now().After(deadline) {
			t.Fatalf("did not complete approved authorization: %d %s", w.Code, w.Body.Bytes())
		}
		time.Sleep(10 * time.Millisecond)
	}
	persisted, err := os.ReadFile(file)
	if err != nil || gjson.GetBytes(persisted, "refresh_token").String() != "github-grant-fixture" ||
		gjson.GetBytes(persisted, "access_token").String() != "inference-secret-fixture" {
		t.Fatalf("saved credential did not retain separate purposes: %v", err)
	}
	record, ok := manager.GetByID("copilot-123.json")
	if !ok || record.Provider != copilot.Provider {
		t.Fatal("approved credential was not published to the live manager")
	}
	accountID.Store(456)
	reloginBody, _ := json.Marshal(
		map[string]string{
			"provider": "copilot", "nonce": nonce, "auth_index": record.EnsureIndex(),
		},
	)
	relogin := httptest.NewRequest(
		http.MethodPost, "/oauth/start", bytes.NewReader(reloginBody),
	).WithContext(util.WithRoundTripper(t.Context(), roundTrip))
	reloginRecorder := httptest.NewRecorder()
	router.ServeHTTP(reloginRecorder, relogin)
	state = gjson.GetBytes(reloginRecorder.Body.Bytes(), "state").String()
	if reloginRecorder.Code != http.StatusOK || state == "" {
		t.Fatalf("targeted device login did not start: %d %s", reloginRecorder.Code, reloginRecorder.Body.Bytes())
	}
	deadline = time.Now().Add(4 * time.Second)
	for {
		w := request(http.MethodGet, "/get-auth-status?state="+state, nonce)
		phase := gjson.GetBytes(w.Body.Bytes(), "phase").String()
		if phase == "error" {
			if !strings.Contains(gjson.GetBytes(w.Body.Bytes(), "error").String(), "does not match") {
				t.Fatalf("targeted login failed for the wrong reason: %s", w.Body.Bytes())
			}
			break
		}
		if phase == "success" || time.Now().After(deadline) {
			t.Fatalf("targeted login did not reject a different account: %s", w.Body.Bytes())
		}
		time.Sleep(10 * time.Millisecond)
	}
	current, err := os.ReadFile(file)
	if err != nil || !bytes.Equal(current, persisted) {
		t.Fatalf("rejected relogin changed the prior credential: %v", err)
	}
	if _, err = os.Stat(filepath.Join(dir, "copilot-456.json")); !os.IsNotExist(err) {
		t.Fatalf("rejected relogin wrote a different credential: %v", err)
	}
}

func TestCopilotManagementQuotaUsesExactScheduledAuthIndex(t *testing.T) {
	manager := coreauth.NewManager(nil, nil, nil)
	h := NewHandlerWithoutConfigFilePath(&config.Config{AuthDir: t.TempDir()}, manager)
	t.Cleanup(func() { _ = h.Close() })
	scheduler := quota.NewSchedulerWithResult(quota.DefaultConfig(), h.FetchCopilotQuota)
	h.SetQuotaScheduler(scheduler)
	for _, id := range []string{"first", "second"} {
		file := "copilot-" + id + ".json"
		record, err := manager.Register(
			t.Context(), &coreauth.Auth{
				ID: file, FileName: file, Provider: copilot.Provider,
				Metadata: map[string]any{
					"type": copilot.Provider, "auth_kind": "oauth", "refresh_token": "grant-fixture-" + id,
					"access_token": "inference-fixture-" + id,
				},
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		revision, _, err := coreauth.QuotaCredentialRevisions(record)
		if err != nil {
			t.Fatal(err)
		}
		scheduler.RegisterBinding(file, quota.TypeCopilot, record.EnsureIndex(), revision)
	}
	second, _ := manager.GetByID("copilot-second.json")
	index := second.EnsureIndex()
	calls := 0
	transport := copilotManagementTransport(
		func(req *http.Request) (*http.Response, error) {
			calls++
			if req.URL.String() != "https://api.github.com/copilot_internal/user" || req.Method != http.MethodGet ||
				req.Header.Get("Authorization") != "Bearer grant-fixture-second" {
				return nil, fmt.Errorf("quota queried a wrong operation, origin, or account")
			}
			return copilotManagementResponse(
				req,
				(`{"private":"never-display","quota_snapshots":{"premium_interactions":{"percent_remaining":27.5,` +
					`"quota_remaining":null}}}`),
			), nil
		},
	)
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.POST("/quota/fetch", h.FetchCredentialQuota)
	query, _ := json.Marshal(map[string]string{"auth_index": index, "provider": copilot.Provider})
	req := httptest.NewRequest(
		http.MethodPost, "/quota/fetch", bytes.NewReader(query),
	).WithContext(util.WithRoundTripper(context.Background(), transport))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusOK || calls != 1 || !bytes.Contains(w.Body.Bytes(), []byte("27.5")) ||
		bytes.Contains(w.Body.Bytes(), []byte("never-display")) || bytes.Contains(
		w.Body.Bytes(), []byte("grant-fixture"),
	) {
		t.Fatalf("quota did not return selected sanitized data: %d calls=%d %s", w.Code, calls, w.Body.Bytes())
	}
}
