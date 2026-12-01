package management

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
)

func TestAPICallAntigravityTOSUsesSelectedOAuthAndPreservesQuotaTransport(t *testing.T) {
	const target = "https://cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary"
	const denial = (`{"error":{"code":403,"status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/` +
		`google.rpc.ErrorInfo","reason":"TOS_VIOLATION","metadata":{"appeal_url":"https://fixture.invalid?private"}}` +
		`]}}`)
	var calls atomic.Int32
	server := httptest.NewTLSServer(
		http.HandlerFunc(
			func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.Method != http.MethodPost || r.Host != "cloudcode-pa.googleapis.com" ||
					r.Header.Get("Content-Type") != "application/json" {
					t.Errorf("quota request changed: %s %s %s", r.Method, r.Host, r.Header.Get("Content-Type"))
				}
				if r.Header.Get("Authorization") == "Bearer fixture-healthy" {
					_, _ = io.WriteString(w, `{"remaining":1}`)
					return
				}
				w.WriteHeader(http.StatusForbidden)
				_, _ = io.WriteString(w, denial)
			},
		),
	)
	t.Cleanup(server.Close)
	installAPICallTLSTestTransport(t, server)
	cfg := &config.Config{Antigravity: config.AntigravityConfig{TOSPauseWindow: "1m"}}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.SetConfig(cfg)
	h := &Handler{cfg: cfg, authManager: manager}
	register := func(id string) *coreauth.Auth {
		auth, err := manager.Register(
			t.Context(), &coreauth.Auth{
				ID: id, Provider: "antigravity", Status: coreauth.StatusActive,
				Metadata: map[string]any{
					"access_token": "fixture-" + id, "refresh_token": "fixture-grant-" + id,
					"expired": time.Now().Add(time.Hour).Format(time.RFC3339),
				},
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		return auth
	}
	violating := register("denied")
	healthy := register("healthy")
	call := func(a *coreauth.Auth, url, draft string) apiCallResponse {
		t.Helper()
		payload, err := json.Marshal(
			map[string]any{
				"method": http.MethodPost, "url": url, "auth_index": a.Index, "draft_token": draft,
				"header": map[string]string{"Authorization": "Bearer $TOKEN$", "Content-Type": "application/json"},
				"data":   `{"project":"fixture-project"}`,
			},
		)
		if err != nil {
			t.Fatal(err)
		}
		response := runConfigListRequest(h.APICall, http.MethodPost, "/api-call", string(payload))
		var body apiCallResponse
		if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &body) != nil {
			t.Fatalf("management request = %d, %s", response.Code, response.Body)
		}
		return body
	}
	if got := call(violating, target, "unbound-draft"); got.StatusCode != http.StatusForbidden || got.Body != denial {
		t.Fatalf("draft request became a stored credential observation: %+v", got)
	}
	if got := call(
		violating, "https://cloudcode-pa.googleapis.com/unrelated", "",
	); got.StatusCode != http.StatusForbidden || got.Body != denial {
		t.Fatalf("unrelated request became a terminal observation: %+v", got)
	}
	if got := call(violating, target, ""); got.StatusCode != http.StatusForbidden || !strings.Contains(
		got.Body, "TOS_VIOLATION",
	) || strings.Contains(got.Body, "private") {
		t.Fatalf("TOS observation was not sanitized: %+v", got)
	}
	stopped, _ := manager.GetByID(violating.ID)
	if !coreauth.HasAntigravityTOSViolation(stopped) {
		t.Fatal("confirmed quota refusal did not stop the selected stored credential")
	}
	if got := call(violating, target, ""); got.StatusCode != http.StatusForbidden || calls.Load() != 3 {
		t.Fatalf("terminal quota retry went upstream: %+v, %d requests", got, calls.Load())
	}
	if got := call(healthy, target, ""); got.StatusCode != http.StatusServiceUnavailable || calls.Load() != 3 {
		t.Fatalf("pool pause did not stop quota upstream: %+v, %d requests", got, calls.Load())
	}
	manager.SetConfig(&config.Config{})
	if got := call(
		healthy, target, "",
	); got.StatusCode != http.StatusOK || got.Body != `{"remaining":1}` || calls.Load() != 4 {
		t.Fatalf("healthy quota call did not resume unchanged: %+v, %d requests", got, calls.Load())
	}
}
