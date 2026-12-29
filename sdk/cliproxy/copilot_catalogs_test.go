package cliproxy

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Pyrokine/CLIProxyAPI/v6/internal/auth/copilot"
	"github.com/Pyrokine/CLIProxyAPI/v6/internal/util"
	coreauth "github.com/Pyrokine/CLIProxyAPI/v6/sdk/cliproxy/auth"
	"github.com/Pyrokine/CLIProxyAPI/v6/sdk/config"
)

func TestCopilotCatalogRequiresAccountDiscovery(t *testing.T) {
	cfg := &config.Config{OAuthExcludedModels: map[string][]string{copilot.Provider: {"claude-opus-5.6"}}}
	s := &Service{cfg: cfg}
	a := &coreauth.Auth{
		ID: t.Name(), Provider: copilot.Provider, Status: coreauth.StatusActive,
		Metadata: map[string]any{
			"type": copilot.Provider, "auth_kind": "oauth", "account_id": "17",
			"refresh_token": "fixture-grant", "access_token": "fixture-inference",
			"base_url": "https://api.business.githubcopilot.com",
			"expired":  time.Now().Add(time.Hour).Format(time.RFC3339),
		},
	}
	r := GlobalModelRegistry()
	t.Cleanup(func() { r.UnregisterClient(a.ID) })
	s.projectDefaultModelRefreshLocked(a, cfg)
	if got := r.GetModelsForClient(a.ID); len(got) != 0 {
		t.Fatalf("published %d unconfirmed models before discovery", len(got))
	}
	ctx := util.WithRoundTripper(
		t.Context(), catalogConfigTransport(
			func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.Path != "/models" {
					t.Fatalf("unexpected directory request: %s %s", req.Method, req.URL.Path)
				}
				return &http.Response{
					StatusCode: http.StatusOK, Body: io.NopCloser(
						strings.NewReader(
							`{"data":[
			{"id":"claude-opus-5.6","supported_endpoints":["/v1/messages"]},
			{"id":"claude-sonnet-5.6","policy":{"state":"disabled"}},
			{"id":"gemini-helium","supported_endpoints":["/chat/completions"]}
		]}`,
						),
					),
				}, nil
			},
		),
	)
	result := s.discoverModelsForRefresh(ctx, modelRefreshJob{auth: a, cfg: cfg})
	if result.err != nil || result.outcome != modelDiscoveryAuthoritativePositive || len(result.models) != 2 {
		t.Fatalf("directory outcome %s, models=%d, err=%v", result.outcome, len(result.models), result.err)
	}
	entry := modelRefreshCacheEntry{source: result.source, outcome: result.outcome, models: result.models}
	if !s.projectModelDiscoveryLocked(a, cfg, entry, r.ClientRegistrationEpoch(a.ID)) {
		t.Fatal("failed to publish eligible account models")
	}
	if got := r.GetModelsForClient(a.ID); len(got) != 1 || got[0].ID != "gemini-helium" {
		t.Fatalf("unexpected published account models: %+v", got)
	}
	entry.outcome = modelDiscoveryAuthoritativeNegative
	if !s.projectModelDiscoveryLocked(a, cfg, entry, r.ClientRegistrationEpoch(a.ID)) ||
		len(r.GetModelsForClient(a.ID)) != 0 {
		t.Fatal("empty account directory kept a model registered")
	}
}
