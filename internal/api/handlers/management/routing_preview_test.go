package management

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/config"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/registry"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/usage"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	coreusage "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/usage"
	"github.com/gin-gonic/gin"
)

func TestPreviewRoutingUsesRevisionAndDoesNotReserve(t *testing.T) {
	const key = "test-private-value-A-last"
	const other = "test-private-value-B-last"
	const target = "test-preview-target"
	const body = `{"key_index":0,"protocol":"openai-response","model":"local-model"}`
	cfg := &config.Config{
		APIKeys: []string{key, other},
		APIKeyRules: map[string]config.APIKeyRule{
			key: {
				Providers: []string{"codex"}, ModelMappings: map[string]string{"local-model": target},
				Limits: []config.APIKeyPolicyLimit{{Window: "24h", Requests: 1, Tokens: 100}},
			},
			other: {BlockedModels: []string{target}},
		},
	}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(&publicationCodexExecutor{})
	const id = "private-credential-id"
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: target, ContextLength: 128000}})
	t.Cleanup(func() { reg.UnregisterClient(id) })
	if _, err := manager.Register(
		coreauth.WithSkipPersist(t.Context()), &coreauth.Auth{
			ID: id, Provider: "codex", Status: coreauth.StatusActive,
			Attributes: map[string]string{"api_key": "private-upstream"},
		},
	); err != nil {
		t.Fatal(err)
	}
	h := &Handler{cfg: cfg, authManager: manager, managementProofKey: "synthetic-test"}
	etag := h.apiKeysRevision(cfg.APIKeys)
	preview := func(body, rev string, want int) routingPreviewResponse {
		t.Helper()
		rr := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rr)
		c.Request = httptest.NewRequest(http.MethodPost, "/v0/management/routing/preview", strings.NewReader(body))
		c.Request.Header.Set("If-Match", rev)
		h.PreviewRouting(c)
		if rr.Code != want || rr.Header().Get("Cache-Control") != "no-store" ||
			strings.Contains(rr.Body.String(), "private-") || strings.Contains(rr.Body.String(), "sha256:") {
			t.Fatalf("preview response %d: %s", rr.Code, rr.Body.String())
		}
		var result routingPreviewResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	preview(body, "", 400)
	preview(body, "stale", 412)
	preview(strings.Replace(body, "0,", "-1,", 1), etag, 412)
	preview(strings.Replace(body, "openai-response", "unknown", 1), etag, 400)
	preview(strings.Replace(body, `"key_index":0`, `"api_key":"`+key+`"`, 1), etag, 400)
	got := preview(body, etag, 200)
	if got.Reason != "" || got.Model != target || got.MappedModel != target || got.BalanceStatus != "unavailable" ||
		got.Capacity == nil || got.Capacity.ContextLength != 128000 {
		t.Fatalf("initial: %+v", got)
	}
	if got.BodyLimitBytes != 50<<20 || got.BodyLimitSource != "endpoint" {
		t.Fatalf("unexpected default body limit: %+v", got)
	}
	cfg.MaxRequestBodyBytes = 8 << 20
	if smaller := preview(body, etag, 200); smaller.BodyLimitBytes != 8<<20 ||
		smaller.BodyLimitSource != "max-request-body-bytes" {
		t.Fatalf("deployment limit missing: %+v", smaller)
	}
	cfg.MaxRequestBodyBytes = 100 << 20
	if larger := preview(body, etag, 200); larger.BodyLimitBytes != 50<<20 || larger.BodyLimitSource != "endpoint" {
		t.Fatalf("deployment limit raised endpoint cap: %+v", larger)
	}
	p := usage.NewPersister(t.TempDir(), config.UsageRetention{Days: -1})
	p.Start(t.Context())
	t.Cleanup(p.Stop)
	h.SetUsagePersister(p)
	for range 2 {
		got := preview(body, etag, 200)
		if got.BalanceStatus != "available" || len(got.Windows) != 1 || got.Windows[0].Requests.Available != 1 ||
			got.Windows[0].Tokens == nil || got.Windows[0].Tokens.Available != 100 {
			t.Fatalf("balance: %+v", got)
		}
	}
	if _, err := p.ReserveAPIKey(
		t.Context(), coreusage.APIKeyReservationRequest{
			KeyIdentity: coreusage.HashAPIKeyIdentity(key), LogicalRequestID: "real-reservation",
			CanonicalModel: target,
			Limits:         []coreusage.APIKeyPolicyLimit{{Window: 24 * time.Hour, Requests: 1}},
		},
	); err != nil {
		t.Fatal(err)
	}
	if got := preview(body, etag, 200); got.BalanceStatus != "exhausted" || got.Windows[0].Requests.Reserved != 1 {
		t.Fatalf("reserved: %+v", got)
	}
	cfg.Home.Enabled = true
	got = preview(body, etag, 200)
	if !got.External || got.Reason != "external" || len(got.Candidates) != 0 || got.Model != "" {
		t.Fatalf("external: %+v", got)
	}
	cfg.Home.Enabled = false
	cfg.APIKeys[0], cfg.APIKeys[1] = cfg.APIKeys[1], cfg.APIKeys[0]
	preview(body, etag, 412)
	got = preview(strings.Replace(body, "local-model", target, 1), h.apiKeysRevision(cfg.APIKeys), 200)
	if got.Reason != "model_blocked" || got.BalanceStatus != "unlimited" || len(got.Candidates) != 0 {
		t.Fatalf("reordered: %+v", got)
	}
}
