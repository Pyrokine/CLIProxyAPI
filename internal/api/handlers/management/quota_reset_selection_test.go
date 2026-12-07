package management

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/quota"
	"github.com/gin-gonic/gin"
)

func selectedResetFixture(t *testing.T) *codexResetProbeFixture {
	t.Helper()
	data := fmt.Sprintf(
		`{"rate_limit_reset_credits":{"available_count":2},"rate_limit_reset_credits_details":{"credits":[{"id":"selected+001","reset_type":"codex_rate_limits","status":"available","expires_at":%q},{"id":"other","reset_type":"codex_rate_limits","status":"available","expires_at":%q}]}}`,
		time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano),
		time.Now().Add(2*time.Hour).UTC().Format(time.RFC3339Nano),
	)
	return newCodexResetProbeFixture(
		t, func(context.Context, *quota.Entry) ([]byte, error) { return []byte(data), nil },
	)
}

func selectedResetRequest(h *Handler, authIndex string, fields map[string]string) *httptest.ResponseRecorder {
	body := map[string]string{"auth_index": authIndex}
	for key, value := range fields {
		body[key] = value
	}
	encoded, _ := json.Marshal(body)
	response := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(response)
	c.Request = httptest.NewRequest(http.MethodPost, "/v0/management/reset-quota", strings.NewReader(string(encoded)))
	c.Request.Header.Set("Content-Type", "application/json")
	h.ResetQuota(c)
	return response
}

func TestSelectedCodexResetTransmitsExactIDsAndDoesNotReplay(t *testing.T) {
	f := selectedResetFixture(t)
	f.consumeHook = func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if body["credit_id"] != "selected+001" || body["redeem_request_id"] != "confirmation-time-random" {
			t.Errorf("submitted IDs=%v", body)
		}
		_, _ = w.Write([]byte(`{"code":"reset"}`))
	}
	fields := map[string]string{"credit_id": "selected+001", "redeem_request_id": "confirmation-time-random"}
	first := selectedResetRequest(f.handler, f.auth.Index, fields)
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"consumed":true`) {
		t.Fatalf("selected reset: %d %s", first.Code, first.Body)
	}
	second := selectedResetRequest(f.handler, f.auth.Index, fields)
	if second.Code != http.StatusOK || f.consumeCalls.Load() != 1 || f.probeCalls.Load() != 1 {
		t.Fatalf(
			"duplicate replayed: status=%d consume=%d probe=%d", second.Code, f.consumeCalls.Load(),
			f.probeCalls.Load(),
		)
	}
}

func TestSelectedCodexResetRejectsInvalidSelectionBeforeConsumption(t *testing.T) {
	for _, fields := range []map[string]string{
		{"credit_id": "selected+001"}, {"redeem_request_id": "confirmation"},
		{"credit_id": "selected+001", "redeem_request_id": ""},
		{"credit_id": "selected+001", "redeem_request_id": "bad\nidentifier"},
		{"credit_id": "selected+001", "redeem_request_id": strings.Repeat("x", 257)},
		{"credit_id": "not-returned", "redeem_request_id": "confirmation"},
		{"credit_id": "reset-credit-1", "redeem_request_id": "confirmation"},
	} {
		f := selectedResetFixture(t)
		response := selectedResetRequest(f.handler, f.auth.Index, fields)
		if response.Code != http.StatusBadRequest && response.Code != http.StatusConflict {
			t.Fatalf("invalid request: %d %s", response.Code, response.Body)
		}
		if f.consumeCalls.Load() != 0 {
			t.Fatal("invalid selection consumed a credit")
		}
		assertCodexResetProbeCooldown(t, f)
	}
}

func TestSelectedCodexResetUncertainAndConcurrentRequestsNeverReplay(t *testing.T) {
	t.Run(
		"uncertain", func(t *testing.T) {
			f := selectedResetFixture(t)
			f.consumeHook = func(
				w http.ResponseWriter,
				_ *http.Request,
			) {
				_, _ = w.Write([]byte("invalid confirmation"))
			}
			fields := map[string]string{"credit_id": "selected+001", "redeem_request_id": "same-operation"}
			first := selectedResetRequest(f.handler, f.auth.Index, fields)
			if first.Code != http.StatusBadGateway || !strings.Contains(first.Body.String(), `"phase":"uncertain"`) {
				t.Fatalf("unknown outcome: %d %s", first.Code, first.Body)
			}
			second := selectedResetRequest(f.handler, f.auth.Index, fields)
			if second.Code != http.StatusConflict || f.consumeCalls.Load() != 1 {
				t.Fatalf("uncertain request replayed: %d %s", second.Code, second.Body)
			}
			assertCodexResetProbeCooldown(t, f)
		},
	)
	t.Run(
		"concurrent", func(t *testing.T) {
			f := selectedResetFixture(t)
			fields := map[string]string{"credit_id": "selected+001", "redeem_request_id": "same-operation"}
			var wg sync.WaitGroup
			for range 2 {
				wg.Go(
					func() {
						response := selectedResetRequest(f.handler, f.auth.Index, fields)
						if response.Code != http.StatusOK && response.Code != http.StatusConflict {
							t.Errorf("concurrent reset: %d %s", response.Code, response.Body)
						}
					},
				)
			}
			wg.Wait()
			if f.consumeCalls.Load() != 1 {
				t.Fatalf("concurrent consumption=%d", f.consumeCalls.Load())
			}
		},
	)
}

func TestSelectedCodexResetNullAndExpiredCreditAreRejected(t *testing.T) {
	f := selectedResetFixture(t)
	response := runConfigListRequest(
		f.handler.ResetQuota, http.MethodPost, "/reset-quota",
		`{"auth_index":"`+f.auth.Index+`","credit_id":null,"redeem_request_id":null}`,
	)
	if response.Code != http.StatusBadRequest || f.consumeCalls.Load() != 0 {
		t.Fatalf("null selection consumed: %d %s", response.Code, response.Body)
	}
	expired := fmt.Sprintf(
		`{"rate_limit_reset_credits":{"available_count":2},"rate_limit_reset_credits_details":{"credits":[{"id":"selected+001","reset_type":"codex_rate_limits","status":"available","expires_at":%q},{"id":"other","reset_type":"codex_rate_limits","status":"available","expires_at":%q}]}}`,
		time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano),
		time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano),
	)
	stale := newCodexResetProbeFixture(
		t, func(context.Context, *quota.Entry) ([]byte, error) { return []byte(expired), nil },
	)
	response = selectedResetRequest(
		stale.handler, stale.auth.Index,
		map[string]string{"credit_id": "selected+001", "redeem_request_id": "explicit-confirmation"},
	)
	if response.Code != http.StatusConflict || stale.consumeCalls.Load() != 0 {
		t.Fatalf("expired selection changed credit: %d %s", response.Code, response.Body)
	}
	assertCodexResetProbeCooldown(t, stale)
}
