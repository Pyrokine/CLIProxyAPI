package management

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
)

func TestManagementBcryptRecoveryRetryFollowsVerificationWindow(t *testing.T) {
	synctest.Test(
		t, func(t *testing.T) {
			t.Setenv("MANAGEMENT_PASSWORD", "")
			const ip = "203.0.113.1"
			const key = "synthetic-management-recovery-key"
			hash, err := bcrypt.GenerateFromPassword([]byte(key), bcrypt.MinCost)
			if err != nil {
				t.Fatal(err)
			}
			cfg := &config.Config{AuthDir: t.TempDir()}
			cfg.RemoteManagement.AllowRemote = true
			cfg.RemoteManagement.SecretKey = string(hash)
			h := NewHandler(cfg, "", nil, withEnvSecret(""))
			defer func() { _ = h.Close() }()
			engine := gin.New()
			engine.Use(h.middleware())
			engine.POST("/session", h.CreateManagementSession)
			engine.GET("/status", h.GetRateLimitStatus)
			login := func(provided string) *httptest.ResponseRecorder {
				rec := httptest.NewRecorder()
				engine.ServeHTTP(rec, newRemoteRequest(http.MethodPost, "/session", "Bearer "+provided))
				return rec
			}
			for i := range managementMaxFailures {
				if rec := login(fmt.Sprintf("synthetic-wrong-%d", i)); rec.Code != http.StatusUnauthorized {
					t.Fatalf("invalid credential: status=%d body=%s", rec.Code, rec.Body.String())
				}
			}
			h.attemptsMu.Lock()
			bannedUntil := h.failedAttempts[ip].blockedUntil
			h.attemptsMu.Unlock()
			if !bannedUntil.Equal(time.Now().Add(managementBanDuration)) {
				t.Fatalf("ban deadline = %s, want the full source ban", bannedUntil)
			}
			expectRetry := func(rec *httptest.ResponseRecorder, seconds int) {
				t.Helper()
				var body struct {
					Code              string    `json:"code"`
					RetryAfterSeconds int       `json:"retry_after_seconds"`
					BannedUntil       time.Time `json:"banned_until"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if rec.Code != http.StatusTooManyRequests || body.Code != managementRateLimitCode ||
					body.RetryAfterSeconds != seconds || rec.Header().Get("Retry-After") != strconv.Itoa(seconds) ||
					!body.BannedUntil.Equal(bannedUntil) {
					t.Errorf(
						"recovery retry: status=%d header=%s body=%s, want retry=%ds ban=%s",
						rec.Code, rec.Header().Get("Retry-After"), rec.Body.String(), seconds, bannedUntil,
					)
				}
			}
			expectRetry(login("synthetic-cold-wrong-key"), 30)
			h.attemptsMu.Lock()
			recoveryAt := h.failedAttempts[ip].bcryptRetryAfter
			h.attemptsMu.Unlock()
			if !recoveryAt.Equal(time.Now().Add(managementFailureWindow / managementMaxFailures)) {
				t.Fatalf("recovery deadline = %s, want the existing slow-verification interval", recoveryAt)
			}
			expectRetry(login(key), 30)
			time.Sleep(29 * time.Second)
			expectRetry(login("synthetic-another-wrong-key"), 1)
			expectRetry(login(key), 1)
			h.attemptsMu.Lock()
			unchanged := h.failedAttempts[ip].bcryptRetryAfter.Equal(recoveryAt)
			h.attemptsMu.Unlock()
			if !unchanged {
				t.Fatal("throttled requests changed the slow-verification deadline")
			}
			time.Sleep(time.Second)
			recovered := login(key)
			if recovered.Code != http.StatusCreated {
				t.Fatalf(
					"recovery after verification window: status=%d body=%s", recovered.Code, recovered.Body.String(),
				)
			}
			if rec := login(key); rec.Code != http.StatusCreated {
				t.Fatalf("remembered key during source ban: status=%d body=%s", rec.Code, rec.Body.String())
			}
			expectRetry(login("synthetic-unverified-key"), 30)
			var session struct {
				Token string `json:"session_token"`
			}
			if err := json.Unmarshal(recovered.Body.Bytes(), &session); err != nil {
				t.Fatal(err)
			}
			req := newRemoteRequest(http.MethodGet, "/status", "")
			req.Header.Set(SessionTokenHeader, session.Token)
			status := httptest.NewRecorder()
			engine.ServeHTTP(status, req)
			var state struct {
				BannedIPs []struct {
					BannedUntil time.Time `json:"banned_until"`
				} `json:"banned_ips"`
				Notices []struct {
					Count int `json:"count"`
				} `json:"failed_login_notices"`
			}
			if err := json.Unmarshal(status.Body.Bytes(), &state); err != nil {
				t.Fatal(err)
			}
			if status.Code != http.StatusOK || len(state.BannedIPs) != 1 ||
				!state.BannedIPs[0].BannedUntil.Equal(bannedUntil) || len(state.Notices) != 1 ||
				state.Notices[0].Count != managementMaxFailures {
				t.Fatalf("source ban or shared-IP failure notices changed after recovery: %s", status.Body.String())
			}
		},
	)
}

func TestManagementBcryptRecoveryRetryRespectsBanAndBusyVerifier(t *testing.T) {
	for _, test := range []struct {
		name        string
		ban         time.Duration
		recovery    time.Duration
		busy        bool
		wantSeconds int
	}{
		{name: "recovery rounds up", ban: managementBanDuration, recovery: 1500 * time.Millisecond, wantSeconds: 2},
		{name: "ban expires first", ban: 1500 * time.Millisecond, recovery: 30 * time.Second, wantSeconds: 2},
		{name: "busy verifier retries shortly", ban: managementBanDuration, busy: true, wantSeconds: 1},
		{
			name: "busy verifier preserves source pacing", ban: managementBanDuration, recovery: 30 * time.Second,
			busy: true, wantSeconds: 30,
		},
		{name: "subsecond ban", ban: 500 * time.Millisecond, recovery: 30 * time.Second, wantSeconds: 1},
	} {
		t.Run(
			test.name, func(t *testing.T) {
				synctest.Test(
					t, func(t *testing.T) {
						t.Setenv("MANAGEMENT_PASSWORD", "")
						const key = "synthetic-management-recovery-key"
						hash, err := bcrypt.GenerateFromPassword([]byte(key), bcrypt.MinCost)
						if err != nil {
							t.Fatal(err)
						}
						cfg := &config.Config{AuthDir: t.TempDir()}
						cfg.RemoteManagement.AllowRemote = true
						cfg.RemoteManagement.SecretKey = string(hash)
						h := NewHandler(cfg, "", nil, withEnvSecret(""))
						defer func() { _ = h.Close() }()
						bannedUntil := time.Now().Add(test.ban)
						recoveryAt := time.Now().Add(test.recovery)
						h.attemptsMu.Lock()
						h.failedAttempts["203.0.113.1"] = &attemptInfo{
							blockedUntil: bannedUntil, bcryptRetryAfter: recoveryAt,
						}
						h.attemptsMu.Unlock()
						engine := gin.New()
						engine.Use(h.middleware())
						engine.POST("/session", h.CreateManagementSession)
						if test.busy {
							h.bcryptRetryMu.Lock()
							defer h.bcryptRetryMu.Unlock()
						}
						rec := httptest.NewRecorder()
						engine.ServeHTTP(rec, newRemoteRequest(http.MethodPost, "/session", "Bearer "+key))
						var body struct {
							RetryAfterSeconds int       `json:"retry_after_seconds"`
							BannedUntil       time.Time `json:"banned_until"`
						}
						if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
							t.Fatal(err)
						}
						if rec.Code != http.StatusTooManyRequests || body.RetryAfterSeconds != test.wantSeconds ||
							rec.Header().Get("Retry-After") != strconv.Itoa(test.wantSeconds) ||
							!body.BannedUntil.Equal(bannedUntil) {
							t.Errorf(
								"retry contract: status=%d header=%s body=%s", rec.Code,
								rec.Header().Get("Retry-After"), rec.Body.String(),
							)
						}
						h.attemptsMu.Lock()
						unchanged := h.failedAttempts["203.0.113.1"].bcryptRetryAfter.Equal(recoveryAt)
						h.attemptsMu.Unlock()
						if !unchanged {
							t.Error("unavailable recovery changed the slow-verification deadline")
						}
					},
				)
			},
		)
	}
}
